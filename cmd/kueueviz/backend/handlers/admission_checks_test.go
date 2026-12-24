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

func makeAdmissionCheck(name, controllerName string) *kueue.AdmissionCheck {
	return &kueue.AdmissionCheck{
		Name: name,
		Spec: kueue.AdmissionCheckSpec{
			ControllerName: controllerName,
		},
	}
}

func TestFetchAdmissionChecks(t *testing.T) {
	acA := makeAdmissionCheck("ac-a", "kueue.x-k8s.io/provisioning-request")
	acA.Spec.Parameters = &kueue.AdmissionCheckParametersReference{
		APIGroup: "kueue.x-k8s.io",
		Kind:     "ProvisioningRequestConfig",
		Name:     "prc-1",
	}
	acA.Status.Conditions = []metav1.Condition{
		{Type: kueue.AdmissionCheckActive, Status: metav1.ConditionTrue, Reason: "Active", Message: "Ready"},
	}
	acB := makeAdmissionCheck("ac-b", "kueue.x-k8s.io/multikueue")
	boomErr := errors.New("boom")

	tests := map[string]struct {
		objs    []ctrlclient.Object
		funcs   *interceptor.Funcs
		want    []map[string]any
		wantErr error
	}{
		"returns every admission check": {
			objs: []ctrlclient.Object{acA, acB},
			want: []map[string]any{
				{
					"name": "ac-a",
					"spec": map[string]any{
						"controllerName": "kueue.x-k8s.io/provisioning-request",
						"parameters": map[string]any{
							"apiGroup": "kueue.x-k8s.io",
							"kind":     "ProvisioningRequestConfig",
							"name":     "prc-1",
						},
					},
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type":               "Active",
								"status":             "True",
								"reason":             "Active",
								"message":            "Ready",
								"lastTransitionTime": nil,
							},
						},
					},
				},
				{
					"name": "ac-b",
					"spec": map[string]any{
						"controllerName": "kueue.x-k8s.io/multikueue",
					},
					"status": map[string]any{},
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
			got, err := h.fetchAdmissionChecks(t.Context())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("fetchAdmissionChecks() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchAdmissionChecks() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, toJSONList(t, got), cmpopts.IgnoreMapEntries(func(k string, _ any) bool {
				return k == "metadata"
			})); diff != "" {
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
		"returns cluster queues referencing the admission check": {
			objs: []ctrlclient.Object{ac, cqUsing, cqOther},
			want: map[string]any{
				"name":     "ac-a",
				"metadata": ac.ObjectMeta,
				"spec":     ac.Spec,
				"status":   ac.Status,
				"clusterQueues": []map[string]any{
					{
						"name":      "cq-using",
						"onFlavors": []kueue.ResourceFlavorReference{"on-demand"},
					},
				},
				"omittedPanels": []string{},
			},
		},
		"denied clusterqueues access omits clusterQueues panel": {
			objs: []ctrlclient.Object{ac, cqUsing},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			want: map[string]any{
				"name":          "ac-a",
				"metadata":      ac.ObjectMeta,
				"spec":          ac.Spec,
				"status":        ac.Status,
				"clusterQueues": []map[string]any{},
				"omittedPanels": []string{"clusterQueues"},
			},
		},
		"authorizer error returns service unavailable": {
			objs: []ctrlclient.Object{ac, cqUsing},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, sarErr
			}),
			wantErr: errAuthorizationServiceUnavailable,
		},
		"clusterqueues list error is returned": {
			objs: []ctrlclient.Object{ac},
			funcs: &interceptor.Funcs{
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					if _, ok := list.(*kueue.ClusterQueueList); ok {
						return boomErr
					}
					return c.List(ctx, list, opts...)
				},
			},
			wantErr: boomErr,
		},
		"missing admission check returns error": {
			wantNotFound: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, tc.authorizer)
			got, err := h.fetchAdmissionCheckDetails(t.Context(), "ac-a", middleware.Identity{Username: "alice"})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("fetchAdmissionCheckDetails() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.wantNotFound {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("fetchAdmissionCheckDetails() error = %v, want NotFound error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchAdmissionCheckDetails() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
				t.Errorf("unexpected admission check details (-want,+got):\n%s", diff)
			}
		})
	}
}
