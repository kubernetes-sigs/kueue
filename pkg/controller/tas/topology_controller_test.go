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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestTopologyReconcilerFinalizer(t *testing.T) {
	cases := map[string]struct {
		flavorExists bool
		staleCache   bool
		wantDeleted  bool
	}{
		"kept while a ResourceFlavor references it": {
			flavorExists: true,
		},
		"released when the TAS cache still has a deleted ResourceFlavor": {
			staleCache:  true,
			wantDeleted: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			topology := utiltestingapi.MakeDefaultOneLevelTopology("default")
			topology.Finalizers = []string{kueue.ResourceInUseFinalizerName}
			flavor := utiltestingapi.MakeResourceFlavor("tas").TopologyName("default").Obj()

			builder := utiltesting.NewClientBuilder().WithObjects(topology)
			if err := indexer.SetupIndexes(ctx, utiltesting.AsIndexer(builder)); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			if tc.flavorExists {
				builder = builder.WithObjects(flavor)
			}
			c := builder.Build()
			cache := schdcache.New(c)
			if tc.staleCache {
				cache.AddOrUpdateTopology(log, topology)
				cache.AddOrUpdateResourceFlavor(log, flavor)
			}
			if err := c.Delete(ctx, topology); err != nil {
				t.Fatalf("Could not delete the Topology: %v", err)
			}

			r := newTopologyReconciler(c, nil, cache, nil)
			key := types.NamespacedName{Name: "default"}
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}

			err := c.Get(ctx, key, &kueue.Topology{})
			if deleted := apierrors.IsNotFound(err); deleted != tc.wantDeleted {
				t.Errorf("Topology deleted = %v, want %v (get error: %v)", deleted, tc.wantDeleted, err)
			}
		})
	}
}
