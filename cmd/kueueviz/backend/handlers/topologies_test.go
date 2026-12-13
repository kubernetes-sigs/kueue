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
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	authorizationv1 "k8s.io/api/authorization/v1"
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
	tests := map[string]struct {
		objs      []ctrlclient.Object
		funcs     *interceptor.Funcs
		wantNames []string
		wantErr   bool
	}{
		"returns every topology with levels": {
			objs: []ctrlclient.Object{
				makeTopology("topo-a", "cloud.com/block", "kubernetes.io/hostname"),
				makeTopology("topo-b", "kubernetes.io/hostname"),
			},
			wantNames: []string{"topo-a", "topo-b"},
		},
		"list error is returned": {
			funcs:   listErrorFuncs(errors.New("boom")),
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, nil)
			got, err := h.fetchTopologies(t.Context())
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchTopologies() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			var gotNames []string
			for _, item := range toJSONList(t, got) {
				gotNames = append(gotNames, item["name"].(string))
			}
			if diff := cmp.Diff(tc.wantNames, gotNames); diff != "" {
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

	tests := map[string]struct {
		objs        []ctrlclient.Object
		authorizer  middleware.Authorizer
		wantFlavors []string
		wantOmitted []string
		wantErr     bool
	}{
		"returns matching flavors for the topology": {
			objs:        []ctrlclient.Object{topoA, rfMatch, rfOther, rfPlain},
			wantFlavors: []string{"tas-a"},
			wantOmitted: []string{},
		},
		"denied resourceflavors access omits flavors panel": {
			objs: []ctrlclient.Object{topoA, rfMatch},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			wantFlavors: []string{},
			wantOmitted: []string{"flavors"},
		},
		"missing topology returns error": {
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, nil, tc.objs...), nil, tc.authorizer)
			got, err := h.fetchTopologyDetails(t.Context(), "topo-a", middleware.Identity{Username: "alice"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchTopologyDetails() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			gotFlavors := []string{}
			for _, f := range got["flavors"].([]map[string]any) {
				gotFlavors = append(gotFlavors, f["name"].(string))
			}
			if diff := cmp.Diff(tc.wantFlavors, gotFlavors); diff != "" {
				t.Errorf("unexpected flavors (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantOmitted, got["omittedPanels"]); diff != "" {
				t.Errorf("unexpected omittedPanels (-want,+got):\n%s", diff)
			}
		})
	}
}
