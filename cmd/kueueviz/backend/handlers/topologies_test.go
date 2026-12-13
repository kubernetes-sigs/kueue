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

package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func makeTopology(name string, levels ...string) *kueue.Topology {
	topoLevels := make([]kueue.TopologyLevel, len(levels))
	for i, l := range levels {
		topoLevels[i] = kueue.TopologyLevel{NodeLabel: l}
	}
	return &kueue.Topology{
		Name: name,
		Spec: kueue.TopologySpec{Levels: topoLevels},
	}
}

func TestFetchTopologies(t *testing.T) {
	boomErr := errors.New("boom")

	tests := map[string]struct {
		objs    []ctrlclient.Object
		funcs   *interceptor.Funcs
		want    []map[string]any
		wantErr error
	}{
		"returns every topology with levels": {
			objs: []ctrlclient.Object{
				makeTopology("topo-a", "cloud.com/block", "kubernetes.io/hostname"),
				makeTopology("topo-b", "kubernetes.io/hostname"),
			},
			want: []map[string]any{
				{
					"name": "topo-a",
					"spec": map[string]any{
						"levels": []any{
							map[string]any{"nodeLabel": "cloud.com/block"},
							map[string]any{"nodeLabel": "kubernetes.io/hostname"},
						},
					},
				},
				{
					"name": "topo-b",
					"spec": map[string]any{
						"levels": []any{
							map[string]any{"nodeLabel": "kubernetes.io/hostname"},
						},
					},
				},
			},
		},
		"list error is returned": {
			funcs:   listErrorFuncs(boomErr),
			wantErr: boomErr,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, nil)
			got, err := h.fetchTopologies(t.Context())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("fetchTopologies() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchTopologies() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, toJSONList(t, got), cmpopts.IgnoreMapEntries(func(k string, _ any) bool {
				return k == "metadata"
			})); diff != "" {
				t.Errorf("unexpected topologies (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFetchTopologyDetails(t *testing.T) {
	topoA := makeTopology("topo-a", "cloud.com/block", "kubernetes.io/hostname")
	rfMatch := makeResourceFlavor("tas-a", map[string]string{"pool": "tas"})
	rfMatch.Spec.TopologyName = new(kueue.TopologyReference("topo-a"))
	rfOther := makeResourceFlavor("tas-b", map[string]string{"pool": "other"})
	rfOther.Spec.TopologyName = new(kueue.TopologyReference("topo-other"))
	rfPlain := makeResourceFlavor("plain", nil)
	sarErr := errors.New("sar failed")
	boomErr := errors.New("boom")

	tests := map[string]struct {
		objs         []ctrlclient.Object
		funcs        *interceptor.Funcs
		authorizer   middleware.Authorizer
		want         map[string]any
		wantErr      error
		wantNotFound bool
	}{
		"returns matching flavors for the topology": {
			objs: []ctrlclient.Object{topoA, rfMatch, rfOther, rfPlain},
			want: map[string]any{
				"name":     "topo-a",
				"metadata": topoA.ObjectMeta,
				"spec":     topoA.Spec,
				"flavors": []map[string]any{
					{
						"name":       "tas-a",
						"nodeLabels": map[string]string{"pool": "tas"},
					},
				},
				"omittedPanels": []string{},
			},
		},
		"denied resourceflavors access omits flavors panel": {
			objs: []ctrlclient.Object{topoA, rfMatch},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			want: map[string]any{
				"name":          "topo-a",
				"metadata":      topoA.ObjectMeta,
				"spec":          topoA.Spec,
				"flavors":       []map[string]any{},
				"omittedPanels": []string{"flavors"},
			},
		},
		"authorizer error returns service unavailable": {
			objs: []ctrlclient.Object{topoA, rfMatch},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, sarErr
			}),
			wantErr: errAuthorizationServiceUnavailable,
		},
		"resourceflavors list error is returned": {
			objs: []ctrlclient.Object{topoA},
			funcs: &interceptor.Funcs{
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					if _, ok := list.(*kueue.ResourceFlavorList); ok {
						return boomErr
					}
					return c.List(ctx, list, opts...)
				},
			},
			wantErr: boomErr,
		},
		"missing topology returns error": {
			wantNotFound: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, tc.authorizer)
			got, err := h.fetchTopologyDetails(t.Context(), "topo-a", middleware.Identity{Username: "alice"})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("fetchTopologyDetails() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.wantNotFound {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("fetchTopologyDetails() error = %v, want NotFound error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchTopologyDetails() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
				t.Errorf("unexpected topology details (-want,+got):\n%s", diff)
			}
		})
	}
}
