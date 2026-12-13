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

func makeAdmissionCheck(name, controllerName string) *kueue.AdmissionCheck {
	return &kueue.AdmissionCheck{
		Name: name,
		Spec: kueue.AdmissionCheckSpec{
			ControllerName: controllerName,
		},
	}
}

func TestFetchAdmissionChecks(t *testing.T) {
	tests := map[string]struct {
		objs      []ctrlclient.Object
		funcs     *interceptor.Funcs
		wantNames []string
		wantErr   bool
	}{
		"returns every admission check": {
			objs: []ctrlclient.Object{
				makeAdmissionCheck("ac-a", "kueue.x-k8s.io/provisioning-request"),
				makeAdmissionCheck("ac-b", "kueue.x-k8s.io/multikueue"),
			},
			wantNames: []string{"ac-a", "ac-b"},
		},
		"list error is returned": {
			funcs:   listErrorFuncs(errors.New("boom")),
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, nil)
			got, err := h.fetchAdmissionChecks(t.Context())
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchAdmissionChecks() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			var gotNames []string
			for _, item := range toJSONList(t, got) {
				gotNames = append(gotNames, item["name"].(string))
			}
			if diff := cmp.Diff(tc.wantNames, gotNames); diff != "" {
				t.Errorf("unexpected admission checks (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFetchAdmissionCheckDetails(t *testing.T) {
	ac := makeAdmissionCheck("ac-a", "kueue.x-k8s.io/provisioning-request")
	cqUsing := makeClusterQueue("cq-using", "")
	cqUsing.Spec.AdmissionChecksStrategy = &kueue.AdmissionChecksStrategy{
		AdmissionChecks: []kueue.AdmissionCheckStrategyRule{
			{Name: "ac-a", OnFlavors: []kueue.ResourceFlavorReference{"on-demand"}},
		},
	}
	cqOther := makeClusterQueue("cq-other", "")

	tests := map[string]struct {
		objs              []ctrlclient.Object
		authorizer        middleware.Authorizer
		wantClusterQueues []string
		wantOmitted       []string
		wantErr           bool
	}{
		"returns cluster queues referencing the admission check": {
			objs:              []ctrlclient.Object{ac, cqUsing, cqOther},
			wantClusterQueues: []string{"cq-using"},
			wantOmitted:       []string{},
		},
		"denied clusterqueues access omits clusterQueues panel": {
			objs: []ctrlclient.Object{ac, cqUsing},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			wantClusterQueues: []string{},
			wantOmitted:       []string{"clusterQueues"},
		},
		"missing admission check returns error": {
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, nil, tc.objs...), nil, tc.authorizer)
			got, err := h.fetchAdmissionCheckDetails(t.Context(), "ac-a", middleware.Identity{Username: "alice"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchAdmissionCheckDetails() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			gotCQs := []string{}
			for _, q := range got["clusterQueues"].([]map[string]any) {
				gotCQs = append(gotCQs, q["name"].(string))
			}
			if diff := cmp.Diff(tc.wantClusterQueues, gotCQs); diff != "" {
				t.Errorf("unexpected clusterQueues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantOmitted, got["omittedPanels"]); diff != "" {
				t.Errorf("unexpected omittedPanels (-want,+got):\n%s", diff)
			}
		})
	}
}
