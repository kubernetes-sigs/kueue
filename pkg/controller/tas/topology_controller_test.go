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

	"github.com/google/go-cmp/cmp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestTopologyReconcilerFinalizerOnDeletion(t *testing.T) {
	cases := map[string]struct {
		flavorsInClient   []client.Object
		flavorsInTASCache []*kueue.ResourceFlavor
		wantFinalizerKept bool
	}{
		"topology referenced by a ResourceFlavor keeps the finalizer": {
			flavorsInClient:   []client.Object{utiltestingapi.MakeResourceFlavor("rf").TopologyName("t1").Obj()},
			wantFinalizerKept: true,
		},
		"topology referenced only by a ResourceFlavor of another topology gets the finalizer removed": {
			flavorsInClient: []client.Object{utiltestingapi.MakeResourceFlavor("rf").TopologyName("t2").Obj()},
		},
		"topology with no referencing ResourceFlavors gets the finalizer removed": {},
		"topology still referenced only in a stale TAS cache gets the finalizer removed": {
			flavorsInTASCache: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("rf").TopologyName("t1").Obj()},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			now := metav1.Now()
			topology := utiltestingapi.MakeTopology("t1").Levels("kubernetes.io/hostname").Obj()
			topology.Finalizers = []string{kueue.ResourceInUseFinalizerName}
			topology.DeletionTimestamp = &now

			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(topology).
				WithObjects(tc.flavorsInClient...)
			if err := indexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
				t.Fatalf("Failed to set up indexes: %v", err)
			}
			cl := clientBuilder.Build()

			cqCache := schdcache.New(cl)
			cqCache.AddOrUpdateTopology(log, topology)
			for _, rf := range tc.flavorsInTASCache {
				cqCache.AddOrUpdateResourceFlavor(log, rf)
			}

			r := newTopologyReconciler(cl, nil, cqCache, nil)
			got, err := r.Reconcile(ctx, reconcile.Request{Name: "t1"})
			if err != nil {
				t.Fatalf("Unexpected reconcile error: %v", err)
			}
			if diff := cmp.Diff(reconcile.Result{}, got); diff != "" {
				t.Errorf("Unexpected reconcile result (-want,+got):\n%s", diff)
			}

			gotTopology := &kueue.Topology{}
			getErr := cl.Get(ctx, types.NamespacedName{Name: "t1"}, gotTopology)
			if tc.wantFinalizerKept {
				if getErr != nil {
					t.Fatalf("Unexpected error getting topology: %v", getErr)
				}
				if diff := cmp.Diff([]string{kueue.ResourceInUseFinalizerName}, gotTopology.Finalizers); diff != "" {
					t.Errorf("Unexpected finalizers (-want,+got):\n%s", diff)
				}
				return
			}
			// The fake client deletes a terminating object once its last
			// finalizer is removed.
			if !apierrors.IsNotFound(getErr) {
				t.Errorf("Expected the topology to be deleted after finalizer removal, got error %v, finalizers %v", getErr, gotTopology.Finalizers)
			}
		})
	}
}
