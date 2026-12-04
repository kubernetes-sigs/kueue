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

package tas

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestTopologyNotifyResourceFlavorUpdate(t *testing.T) {
	cases := map[string]struct {
		oldRF       *kueue.ResourceFlavor
		newRF       *kueue.ResourceFlavor
		wantRequeue []reconcile.Request
	}{
		"update unsets topologyName": {
			oldRF:       utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").Obj(),
			newRF:       utiltestingapi.MakeResourceFlavor("rf").Obj(),
			wantRequeue: []reconcile.Request{{Name: "topo-a"}},
		},
		"update changes topologyName": {
			oldRF:       utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").Obj(),
			newRF:       utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-b").Obj(),
			wantRequeue: []reconcile.Request{{Name: "topo-a"}},
		},
		"update sets topologyName from nil": {
			oldRF: utiltestingapi.MakeResourceFlavor("rf").Obj(),
			newRF: utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").Obj(),
		},
		"update keeps topologyName unchanged": {
			oldRF: utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").NodeLabel("k", "v1").Obj(),
			newRF: utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").NodeLabel("k", "v2").Obj(),
		},
		"create with topologyName enqueues nothing": {
			newRF: utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").Obj(),
		},
		"delete with topologyName enqueues topology": {
			oldRF:       utiltestingapi.MakeResourceFlavor("rf").TopologyName("topo-a").Obj(),
			wantRequeue: []reconcile.Request{{Name: "topo-a"}},
		},
		"delete without topologyName enqueues nothing": {
			oldRF: utiltestingapi.MakeResourceFlavor("rf").Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			r := newTopologyReconciler(nil, nil, nil, nil)
			r.NotifyResourceFlavorUpdate(tc.oldRF, tc.newRF)

			h := &resourceFlavorHandler{}
			q := &utiltesting.MockTypedRateLimitingInterface{}
			for len(r.rfUpdateCh) > 0 {
				h.Generic(ctx, <-r.rfUpdateCh, q)
			}

			if diff := cmp.Diff(tc.wantRequeue, q.Items, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected requeued Topologies (-want +got):\n%s", diff)
			}
		})
	}
}

func TestTopologyResourceFlavorHandlerIgnoresNonResourceFlavor(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	h := &resourceFlavorHandler{}
	q := &utiltesting.MockTypedRateLimitingInterface{}
	h.Generic(ctx, event.GenericEvent{Object: &corev1.Node{}}, q)
	if len(q.Items) != 0 {
		t.Errorf("Expected no requeued Topologies for non-ResourceFlavor event, got %v", q.Items)
	}
}

type resourceFlavorUpdateWatcherFunc func(oldRF, newRF *kueue.ResourceFlavor)

func (f resourceFlavorUpdateWatcherFunc) NotifyResourceFlavorUpdate(oldRF, newRF *kueue.ResourceFlavor) {
	f(oldRF, newRF)
}

func TestTopologyReconcilerNotifiedAfterResourceFlavorCacheUpdate(t *testing.T) {
	now := metav1.NewTime(time.Now().Truncate(time.Second))

	cases := map[string]struct {
		deleteFlavor bool
	}{
		"unset topologyName updates TAS cache before notifying topology reconciler": {
			deleteFlavor: false,
		},
		"delete flavor updates TAS cache before notifying topology reconciler": {
			deleteFlavor: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			topo := utiltestingapi.MakeDefaultOneLevelTopology("topo-a")
			topo.Finalizers = []string{kueue.ResourceInUseFinalizerName}
			topo.DeletionTimestamp = &now
			rf := utiltestingapi.MakeResourceFlavor("rf").
				NodeLabel("node-group", "tas").
				TopologyName(topo.Name).
				Obj()

			cl := utiltesting.NewClientBuilder().WithObjects(topo.DeepCopy(), rf.DeepCopy()).Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			tracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

			cqCache.AddOrUpdateTopology(log, topo.DeepCopy())
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())

			topoRec := newTopologyReconciler(cl, qManager, cqCache, tracker)
			qManager.AddResourceFlavorUpdateWatcher(topoRec)
			var notified bool
			qManager.AddResourceFlavorUpdateWatcher(resourceFlavorUpdateWatcherFunc(func(_, _ *kueue.ResourceFlavor) {
				notified = true
				if got := cqCache.TASCache().Get(kueue.ResourceFlavorReference(rf.Name)); got != nil {
					t.Errorf("expected TAS flavor cache entry to be cleared before watcher notification, got %+v", got)
				}
			}))
			rfRec := core.NewResourceFlavorReconciler(cl, qManager, cqCache, tracker)

			if tc.deleteFlavor {
				rfRec.Delete(event.TypedDeleteEvent[*kueue.ResourceFlavor]{Object: rf.DeepCopy()})
			} else {
				unsetRF := rf.DeepCopy()
				unsetRF.Spec.TopologyName = nil
				rfRec.Update(event.TypedUpdateEvent[*kueue.ResourceFlavor]{
					ObjectOld: rf.DeepCopy(),
					ObjectNew: unsetRF,
				})
			}

			if !notified {
				t.Fatal("expected ResourceFlavorUpdateWatcher to be notified")
			}

			h := &resourceFlavorHandler{}
			q := &utiltesting.MockTypedRateLimitingInterface{}
			for len(topoRec.rfUpdateCh) > 0 {
				h.Generic(ctx, <-topoRec.rfUpdateCh, q)
			}
			wantRequeue := []reconcile.Request{{Name: topo.Name}}
			if diff := cmp.Diff(wantRequeue, q.Items); diff != "" {
				t.Fatalf("Unexpected requeued Topologies (-want +got):\n%s", diff)
			}

			if _, err := topoRec.Reconcile(ctx, q.Items[0]); err != nil {
				t.Fatalf("Reconcile() returned error: %v", err)
			}

			var got kueue.Topology
			err := cl.Get(ctx, client.ObjectKeyFromObject(topo), &got)
			if !apierrors.IsNotFound(err) {
				t.Errorf("expected terminating Topology to be deleted after finalizer removal, got err=%v finalizers=%v", err, got.Finalizers)
			}
		})
	}
}
