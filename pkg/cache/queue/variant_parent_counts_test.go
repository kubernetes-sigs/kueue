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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/featuregate"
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
			if diff := cmp.Diff([]int{tc.wantActive, tc.wantInadmissible}, []int{gotActive, gotInadmissible}); diff != "" {
				t.Errorf("excess() active and inadmissible (-want,+got):\n%s", diff)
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
		featureGates map[featuregate.Feature]bool
		// customLabels has no Workload custom label.
		customLabels     []config.ControllerMetricsCustomLabel
		wantActive       int
		wantInadmissible int
	}{
		"gate enabled": {
			featureGates:     map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			wantActive:       2,
			wantInadmissible: 0,
		},
		"gate disabled": {
			wantActive:       3,
			wantInadmissible: 1,
		},
		"gate enabled with a ClusterQueue custom label only": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabels: []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
			},
			wantActive:       2,
			wantInadmissible: 0,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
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

			// Check one Variant out and requeue another one as inadmissible.
			if inflight := cq.Pop(); inflight == nil {
				t.Fatal("expected to pop a workload")
			}
			cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			vp, lqc := cq.workloads.variantParents.parentCounts, cq.workloads.localQueueCounts
			// The Variant trackers hold no label set at all, not even one with a zero count.
			if diff := cmp.Diff([]int{0, 0, 0}, []int{
				len(maps.Collect(vp.activeVariants.Iter())) + len(maps.Collect(vp.inadmissibleVariants.Iter())),
				len(vp.parents),
				len(lqc.parentCounts),
			}); diff != "" {
				t.Errorf("After insertion and status changes: Variant label sets, Parent entries and LocalQueue parentCounts (-want,+got):\n%s", diff)
			}

			active, inadmissible := cq.Pending()
			if diff := cmp.Diff([]int{tc.wantActive, tc.wantInadmissible}, []int{active, inadmissible}); diff != "" {
				t.Errorf("Pending() active and inadmissible (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantActive+tc.wantInadmissible, cq.PendingTotal()); diff != "" {
				t.Errorf("PendingTotal() (-want,+got):\n%s", diff)
			}
			// The LocalQueue counts include the inflight Variant in active.
			lqActive, lqInadmissible := cq.PendingInLocalQueue(lqRef)
			if diff := cmp.Diff([]int{tc.wantActive, tc.wantInadmissible}, []int{lqActive, lqInadmissible}); diff != "" {
				t.Errorf("PendingInLocalQueue() active and inadmissible (-want,+got):\n%s", diff)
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

// The pending breakdown of a ClusterQueue and of its LocalQueue counts each Parent once, in one status, under the label values of the Parent Workload.
// Its totals match Pending(), and no Parent entry or LocalQueue Parent counts are left once no Variant is pending.
func TestPendingBreakdownCountsEachParentOnce(t *testing.T) {
	now := time.Now()
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	regular := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq")
	variant := regular.Clone().ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent")
	parent := utiltestingapi.MakeWorkload("parent", defaultNamespace).UID("uid-parent").ParentVariant()
	teamLabel := utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b").Obj()
	teamAnnotation := utiltestingapi.MakeCustomLabel("team").SourceAnnotationKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b").Obj()

	tests := map[string]struct {
		featureGates map[featuregate.Feature]bool
		// customLabel is the team custom label, which takes its value from a Workload label or annotation.
		customLabel config.ControllerMetricsCustomLabel
		// parents are the Parent Workloads whose label values are recorded.
		// A Variant of any other Parent counts under the label values of a Workload without the custom labels, as before the queue manager sees its Parent.
		parents []*kueue.Workload
		// workloads are pushed in order.
		workloads []*kueue.Workload
		// inflight is the number of workloads that are then popped and kept inflight.
		inflight int
		// inadmissible is the number of workloads that are then popped and requeued as inadmissible.
		inadmissible int
		// noFit requeues them as not fitting, with one scheduling hash on every workload.
		// A BestEffortFIFO ClusterQueue then bulk-moves their active equivalents to inadmissible, which is the other way a Variant leaves the heap.
		noFit bool
		// requeueInadmissible then moves the inadmissible workloads back to active, as the inadmissible workload requeuer does.
		requeueInadmissible bool
		// deleted are the names of the workloads that are then deleted.
		deleted []string
		// updates are then pushed in order, at the end.
		updates          []*kueue.Workload
		wantActive       map[string]int
		wantInadmissible map[string]int
		// wantParents are the names of the Parents with pending Variants, which have Parent entries.
		wantParents []string
		// wantVariantStatuses are the statuses whose per-LocalQueue Variant counts hold "lq".
		wantVariantStatuses []string
	}{
		"active, inflight and inadmissible Variants of one Parent and a regular Workload": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
				regular.Clone().Name("regular").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
			},
			inflight:            1,
			inadmissible:        1,
			wantActive:          map[string]int{"a": 1, "b": 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"active", "inadmissible"},
		},
		"all Variants of one Parent inadmissible": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:        3,
			wantInadmissible:    map[string]int{"a": 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"inadmissible"},
		},
		// The Variants carry another label than their Parent, so a Variant moved without its Parent would show up under its own label.
		"inadmissible Variants requeued to active": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:        3,
			requeueInadmissible: true,
			wantActive:          map[string]int{"b": 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"active"},
		},
		"active Variants bulk-moved to inadmissible with an equivalent one that does not fit": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:        1,
			noFit:               true,
			wantInadmissible:    map[string]int{"b": 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"inadmissible"},
		},
		"label update on an inadmissible Variant": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
				// A regular Workload under the old label keeps a wrong second decrement of that label visible.
				regular.Clone().Name("regular").Label("team", "a").Creation(now.Add(3 * time.Second)).Obj(),
			},
			inadmissible:        4,
			updates:             []*kueue.Workload{variant.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).Obj()},
			wantInadmissible:    map[string]int{"a": 2},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"inadmissible"},
		},
		"Parent counts under its own label that no Variant carries": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
			},
			inadmissible:        1,
			wantActive:          map[string]int{"b": 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"active", "inadmissible"},
		},
		"Variants of two Parents with different labels": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Name("parent-a").UID("uid-parent-a").Label("team", "a").Obj(),
				parent.Clone().Name("parent-b").UID("uid-parent-b").Label("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				regular.Clone().
					Name("variant-a-0").
					Label("team", "a").
					Creation(now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-a", "uid-parent-a").
					Obj(),
				regular.Clone().Name("variant-b-0").Label("team", "b").Creation(now).ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-b", "uid-parent-b").Obj(),
				regular.Clone().
					Name("variant-a-1").
					Label("team", "a").
					Creation(now.Add(time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-a", "uid-parent-a").
					Obj(),
				regular.Clone().
					Name("variant-b-1").
					Label("team", "b").
					Creation(now.Add(time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-b", "uid-parent-b").
					Obj(),
			},
			wantActive:          map[string]int{"a": 1, "b": 1},
			wantParents:         []string{"parent-a", "parent-b"},
			wantVariantStatuses: []string{"active"},
		},
		// The team label is not set on a Workload without it, so an unknown Parent counts under the untracked value.
		"unknown Parent with inadmissible Variants": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
			},
			inadmissible:        2,
			wantInadmissible:    map[string]int{config.UntrackedCustomLabelValue: 1},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"inadmissible"},
		},
		"deleting an active Variant while a regular Workload has its label": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				regular.Clone().Name("regular").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			deleted:             []string{"variant-0"},
			wantActive:          map[string]int{"a": 2},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"active"},
		},
		"deleting the last Variant": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible: 1,
			deleted:      []string{"variant-0", "variant-1", "variant-2"},
		},
		"adding Variants of another Parent after deleting the last Variant": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
				parent.Clone().Name("parent-b").UID("uid-parent-b").Label("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				regular.Clone().Name("regular").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible: 1,
			deleted:      []string{"variant-0", "variant-1"},
			updates: []*kueue.Workload{
				regular.Clone().
					Name("variant-2").
					Label("team", "b").
					Creation(now.Add(3*time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-b", "uid-parent-b").
					Obj(),
				regular.Clone().
					Name("variant-3").
					Label("team", "b").
					Creation(now.Add(4*time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-b", "uid-parent-b").
					Obj(),
			},
			wantActive:          map[string]int{"b": 2},
			wantParents:         []string{"parent-b"},
			wantVariantStatuses: []string{"active"},
		},
		// The custom label takes its value from an annotation, which the Variants carry with another value than their Parent.
		"Parent and Variants whose team comes from an annotation": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			customLabel:  teamAnnotation,
			parents: []*kueue.Workload{
				parent.Clone().Annotation("team", "b").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Annotation("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Annotation("team", "a").Creation(now.Add(time.Second)).Obj(),
				regular.Clone().Name("regular").Annotation("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:        1,
			wantActive:          map[string]int{"a": 1, "b": 1},
			wantInadmissible:    map[string]int{},
			wantParents:         []string{"parent"},
			wantVariantStatuses: []string{"active", "inadmissible"},
		},
		"gate disabled": {
			customLabel: teamLabel,
			parents: []*kueue.Workload{
				parent.Clone().Label("team", "a").Obj(),
			},
			workloads: []*kueue.Workload{
				variant.Clone().Name("variant-0").Label("team", "a").Creation(now).Obj(),
				variant.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				variant.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
				regular.Clone().Name("regular").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
			},
			inflight:         1,
			inadmissible:     1,
			wantActive:       map[string]int{"a": 2, "b": 1},
			wantInadmissible: map[string]int{"a": 1},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{tc.customLabel})
			parents := newParentLabels()
			for _, p := range tc.parents {
				parents.store(cl, p)
			}
			cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now), withParentLabels(parents))
			requeueReason := RequeueReasonGeneric
			if tc.noFit {
				cq.queueingStrategy = kueue.BestEffortFIFO
				requeueReason = RequeueReasonNoFit
			}
			for _, w := range tc.workloads {
				wInfo := workload.NewInfo(log, w)
				if tc.noFit {
					wInfo.SchedulingHash = "equivalent"
				}
				cq.PushOrUpdate(wInfo)
			}
			for i := range tc.inflight + tc.inadmissible {
				wInfo := cq.Pop()
				if wInfo == nil {
					t.Fatal("expected to pop a workload")
				}
				if i >= tc.inflight {
					cq.requeueIfNotPresent(log, wInfo, false, requeueReason, "")
				}
			}
			if tc.requeueInadmissible {
				cq.namespaceSelector = labels.Everything()
				moved := queueInadmissibleWorkloads(ctx, cq, utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace)))
				if diff := cmp.Diff(tc.inadmissible, moved); diff != "" {
					t.Fatalf("queueInadmissibleWorkloads() moved workloads (-want,+got):\n%s", diff)
				}
			}
			for _, name := range tc.deleted {
				cq.Delete(log, workload.NewReference(defaultNamespace, name))
			}
			for _, w := range tc.updates {
				cq.PushOrUpdate(workload.NewInfo(log, w))
			}

			pendingActive, pendingInadmissible := cq.Pending()
			lqActive, lqInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
			active, inadmissible := cq.PendingBreakdown()
			for _, got := range []struct {
				name                 string
				active, inadmissible *metrics.LabelValsTracker
			}{{"PendingBreakdown()", active, inadmissible}, {"PendingBreakdownInLocalQueue()", lqActive, lqInadmissible}} {
				if diff := cmp.Diff(tc.wantActive, nonZeroCounts(got.active), cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("%s active (-want,+got):\n%s", got.name, diff)
				}
				if diff := cmp.Diff(tc.wantInadmissible, nonZeroCounts(got.inadmissible), cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("%s inadmissible (-want,+got):\n%s", got.name, diff)
				}
				// The per-label counts add up to the totals of Pending().
				if diff := cmp.Diff([]int{pendingActive, pendingInadmissible}, []int{got.active.Total(), got.inadmissible.Total()}); diff != "" {
					t.Errorf("%s totals differ from Pending() (-want,+got):\n%s", got.name, diff)
				}
			}
			vp, lqc := cq.workloads.variantParents, cq.workloads.localQueueCounts
			// The Parent replacement can hide a stale count of the LocalQueue, so its own counts are compared with the inadmissible workloads too.
			wantLQInadmissible := metrics.NewLabelValsTracker()
			for _, wInfo := range cq.workloads.inadmissible {
				metrics.TrackWorkload(cl, wantLQInadmissible, wInfo.Obj)
			}
			gotLQInadmissible := lqc.inadmissible[lqRef]
			if gotLQInadmissible == nil {
				gotLQInadmissible = metrics.NewLabelValsTracker()
			}
			if diff := cmp.Diff(nonZeroCounts(wantLQInadmissible), nonZeroCounts(gotLQInadmissible), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("LocalQueue inadmissible counts differ from the inadmissible workloads (-want,+got):\n%s", diff)
			}
			var wantParentKeys []workload.Reference
			for _, name := range tc.wantParents {
				wantParentKeys = append(wantParentKeys, workload.NewReference(defaultNamespace, name))
			}
			if diff := cmp.Diff(wantParentKeys, slices.Sorted(maps.Keys(vp.parentCounts.parents)), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Parent entries (-want,+got):\n%s", diff)
			}
			// All workloads are in one LocalQueue, which has Parent counts exactly while a Parent has pending Variants.
			var wantLQParentCounts []utilqueue.LocalQueueReference
			if len(tc.wantParents) > 0 {
				wantLQParentCounts = []utilqueue.LocalQueueReference{lqRef}
			}
			if diff := cmp.Diff(wantLQParentCounts, slices.Collect(maps.Keys(lqc.parentCounts)), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("LocalQueues with Parent counts (-want,+got):\n%s", diff)
			}
			var gotVariantStatuses []string
			for status, variants := range map[string]map[utilqueue.LocalQueueReference]map[workload.Reference]int{"active": lqc.activeVariants, "inadmissible": lqc.inadmissibleVariants} {
				if diff := cmp.Diff([]utilqueue.LocalQueueReference{lqRef}, slices.Collect(maps.Keys(variants))); diff == "" {
					gotVariantStatuses = append(gotVariantStatuses, status)
				} else if len(variants) != 0 {
					t.Errorf("%s Variant counts of other LocalQueues (-want,+got):\n%s", status, diff)
				}
			}
			slices.Sort(gotVariantStatuses)
			if diff := cmp.Diff(tc.wantVariantStatuses, gotVariantStatuses, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Statuses with Variant counts in the LocalQueue (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestRefreshParentConcurrentWithQueueOperations alternates the Parent label and refreshes the Parent, as after Parent label changes, next to direct ClusterQueue mutations and breakdown reads that don't hold the Manager lock.
// Run it with -race: the refresh relies on the locks of the per-Parent counts, not on ClusterQueue.rwm.
func TestRefreshParentConcurrentWithQueueOperations(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
	parent := utiltestingapi.MakeWorkload("parent", defaultNamespace).UID("uid-parent").ParentVariant().Queue("lq")
	parents := newParentLabels()
	parents.store(cl, parent.Clone().Label("team", "a").Obj())
	cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now), withParentLabels(parents))
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	parentKey := workload.NewReference(defaultNamespace, "parent")
	variant := utiltestingapi.MakeWorkload("", defaultNamespace).
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent")
	cq.PushOrUpdate(workload.NewInfo(log, variant.Clone().Name("variant-0").Creation(now).Obj()))

	const iterations = 200
	otherTeam := map[string]string{"a": "b", "b": "a"}
	// relabeled holds at most one signal of a finished relabel, so it tells that a relabel ended since the last receive, not how many did.
	relabeled := make(chan struct{}, 1)
	opsDone := make(chan struct{})
	// stop ends the goroutines between two of their operations once the test returns, also when it fails at the timeout.
	stop := make(chan struct{})
	defer close(stop)
	// The counters report progress while the test waits for the goroutines below.
	var relabels, ops, midpointSignals, reads atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		team := "a"
		for {
			select {
			case <-stop:
				return
			case <-opsDone:
				// A queue operation recounts the Parent under its current label, so it can repair a missed refresh.
				// The last relabel therefore comes after them, to "c", which no earlier relabel used.
				parents.store(cl, parent.Clone().Label("team", "c").Obj())
				cq.refreshParent(parentKey, lqRef)
				return
			default:
				team = otherTeam[team]
				parents.store(cl, parent.Clone().Label("team", team).Obj())
				cq.refreshParent(parentKey, lqRef)
				relabels.Add(1)
				select {
				case relabeled <- struct{}{}:
				default:
				}
			}
		}
	})
	wg.Go(func() {
		defer close(opsDone)
		for i := range iterations {
			select {
			case <-stop:
				return
			default:
			}
			if i == iterations/2 {
				// A signal can come from a relabel that ended before this point, so drop it and wait for two more.
				// The second of them comes from a relabel that ran entirely between two queue operations.
				select {
				case <-relabeled:
				default:
				}
				for range 2 {
					select {
					case <-relabeled:
						midpointSignals.Add(1)
					case <-stop:
						return
					}
				}
			}
			name := fmt.Sprintf("variant-%d", i+1)
			cq.PushOrUpdate(workload.NewInfo(log, variant.Clone().Name(name).Creation(now.Add(time.Duration(i+1)*time.Second)).Obj()))
			cq.Delete(log, workload.NewReference(defaultNamespace, name))
			ops.Add(1)
		}
	})
	wg.Go(func() {
		for range iterations {
			select {
			case <-stop:
				return
			default:
			}
			cq.PendingBreakdown()
			cq.PendingBreakdownInLocalQueue(lqRef)
			reads.Add(1)
		}
	})
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()
	// The ticker logs progress while the goroutines run longer than usual, so a stall shows where before the timeout.
	progress := time.NewTicker(5 * time.Second)
	defer progress.Stop()
	timeout := time.After(wait.ForeverTestTimeout)
waitLoop:
	for {
		select {
		case <-allDone:
			break waitLoop
		case <-progress.C:
			t.Logf("Waiting for the goroutines, with %d of %d queue operations, %d of 2 midpoint relabel signals, %d relabels and %d of %d reads done",
				ops.Load(), iterations, midpointSignals.Load(), relabels.Load(), reads.Load(), iterations)
		case <-timeout:
			t.Fatalf("Goroutines still running after %v, with %d of %d queue operations, %d of 2 midpoint relabel signals, %d relabels and %d of %d reads done",
				wait.ForeverTestTimeout, ops.Load(), iterations, midpointSignals.Load(), relabels.Load(), reads.Load(), iterations)
		}
	}

	cqActive, cqInadmissible := cq.PendingBreakdown()
	lqActive, lqInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
	for _, got := range []struct {
		name                 string
		active, inadmissible *metrics.LabelValsTracker
	}{{"PendingBreakdown()", cqActive, cqInadmissible}, {"PendingBreakdownInLocalQueue()", lqActive, lqInadmissible}} {
		if diff := cmp.Diff(map[string]int{"c": 1}, nonZeroCounts(got.active)); diff != "" {
			t.Errorf("%s active (-want,+got):\n%s", got.name, diff)
		}
		if diff := cmp.Diff(map[string]int{}, nonZeroCounts(got.inadmissible)); diff != "" {
			t.Errorf("%s inadmissible (-want,+got):\n%s", got.name, diff)
		}
	}
}

// Changes that leave a Parent without pending Variants leave no entry for it, and no Parent count other than the zero counts that clear its series.
// The label set of an unknown Parent is the untracked value, because "" is not a tracked value.
func TestParentCountsLeaveNoEntryWithoutPendingVariants(t *testing.T) {
	cases := map[string]struct {
		// steps are "track active", "untrack active" and "untrack inadmissible" of the Variant, and "refresh" of its Parent.
		steps      []string
		wantActive map[string]int
	}{
		"untrack without a track":           {steps: []string{"untrack active"}},
		"refresh without a pending Variant": {steps: []string{"refresh"}},
		"untrack in a status the Variant was not tracked in": {
			steps:      []string{"track active", "untrack inadmissible", "untrack active"},
			wantActive: map[string]int{config.UntrackedCustomLabelValue: 0},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			_, log := utiltesting.ContextWithLog(t)
			counts := newParentCounts(metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a").Obj(),
			}), nil)
			variant := workload.NewInfo(log, utiltestingapi.MakeWorkload("variant-0", defaultNamespace).
				Queue("lq").
				Creation(time.Now()).
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent").
				Obj())
			parentKey := workload.NewReference(defaultNamespace, "parent")
			for _, s := range tc.steps {
				switch s {
				case "refresh":
					counts.refresh(parentKey)
				case "track active":
					counts.track(parentKey, true, variant)
				case "untrack active":
					counts.untrack(parentKey, true, variant)
				case "untrack inadmissible":
					counts.untrack(parentKey, false, variant)
				default:
					t.Fatalf("Unknown step %q", s)
				}
			}
			if diff := cmp.Diff(0, len(counts.parents)); diff != "" {
				t.Errorf("Parent entries (-want,+got):\n%s", diff)
			}
			// The zero counts are compared too, because a total does not show them.
			if diff := cmp.Diff(tc.wantActive, allCounts(counts.activeParents), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Active Parents (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(map[string]int{}, allCounts(counts.inadmissibleParents)); diff != "" {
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
