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
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func makeClusterQueue(name, cohort string, flavors ...string) *kueue.ClusterQueue {
	var fq []kueue.FlavorQuotas
	for _, f := range flavors {
		fq = append(fq, kueue.FlavorQuotas{Name: kueue.ResourceFlavorReference(f)})
	}
	cq := &kueue.ClusterQueue{
		Name: name,
		Spec: kueue.ClusterQueueSpec{
			CohortName: kueue.CohortReference(cohort),
		},
	}
	if len(fq) > 0 {
		cq.Spec.ResourceGroups = []kueue.ResourceGroup{{Flavors: fq}}
	}
	return cq
}

func makeLocalQueue(namespace, name, clusterQueue string) *kueue.LocalQueue {
	return &kueue.LocalQueue{
		Namespace: namespace,
		Name:      name,
		Spec: kueue.LocalQueueSpec{
			ClusterQueue: kueue.ClusterQueueReference(clusterQueue),
		},
	}
}

func listErrorFuncs(err error) *interceptor.Funcs {
	return &interceptor.Funcs{
		List: func(_ context.Context, _ ctrlclient.WithWatch, _ ctrlclient.ObjectList, _ ...ctrlclient.ListOption) error {
			return err
		},
	}
}

func TestFetchClusterQueues(t *testing.T) {
	errList := errors.New("boom")
	tests := map[string]struct {
		objs      []ctrlclient.Object
		funcs     *interceptor.Funcs
		wantNames []string
		wantEmpty bool
		wantErr   error
	}{
		"no cluster queues returns empty list": {
			wantEmpty: true,
		},
		"returns every cluster queue": {
			objs:      []ctrlclient.Object{makeClusterQueue("cq-a", "team"), makeClusterQueue("cq-b", "")},
			wantNames: []string{"cq-a", "cq-b"},
		},
		"list error is returned": {
			funcs:   listErrorFuncs(errList),
			wantErr: errList,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, nil)

			got, err := h.fetchClusterQueues(t.Context())
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("fetchClusterQueues() error (-want,+got):\n%s", diff)
			}
			if tc.wantEmpty {
				if diff := cmp.Diff([]map[string]any{}, got); diff != "" {
					t.Errorf("unexpected cluster queues (-want,+got):\n%s", diff)
				}
			}

			var gotNames []string
			for _, cq := range got {
				gotNames = append(gotNames, cq["name"].(string))
			}
			if diff := cmp.Diff(tc.wantNames, gotNames); diff != "" {
				t.Errorf("unexpected cluster queue names (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFetchClusterQueuesFields(t *testing.T) {
	cq := makeClusterQueue("cq-a", "team", "on-demand", "spot")
	cq.Status.AdmittedWorkloads = 2
	cq.Status.PendingWorkloads = 3
	cq.Status.ReservingWorkloads = 1

	h := New(newFakeClient(t, nil, cq), nil, nil)
	got, err := h.fetchClusterQueues(t.Context())
	if err != nil {
		t.Fatalf("fetchClusterQueues() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d cluster queues, want 1", len(got))
	}

	item := got[0]
	if item["cohort"] != "team" {
		t.Errorf("cohort = %v, want %q", item["cohort"], "team")
	}
	if diff := cmp.Diff([]string{"on-demand", "spot"}, item["flavors"]); diff != "" {
		t.Errorf("unexpected flavors (-want,+got):\n%s", diff)
	}
	if item["admittedWorkloads"] != int32(2) || item["pendingWorkloads"] != int32(3) || item["reservingWorkloads"] != int32(1) {
		t.Errorf("workload counts = %v/%v/%v, want 2/3/1",
			item["admittedWorkloads"], item["pendingWorkloads"], item["reservingWorkloads"])
	}
}

func TestFetchClusterQueueDetails(t *testing.T) {
	objs := []ctrlclient.Object{
		makeClusterQueue("cq-a", "team", "on-demand"),
		makeLocalQueue("ns-1", "lq-1", "cq-a"),
		makeLocalQueue("ns-1", "lq-2", "cq-a"),
		makeLocalQueue("ns-2", "lq-3", "cq-a"),
		makeLocalQueue("ns-3", "lq-other", "cq-b"),
	}

	tests := map[string]struct {
		objs          []ctrlclient.Object
		funcs         *interceptor.Funcs
		authorizer    middleware.Authorizer
		queueName     string
		wantQueues    []string
		wantOmitted   []string
		wantAuthCalls int
		wantErr       bool
	}{
		"without authorizer lists every local queue of the cluster queue": {
			objs:        objs,
			queueName:   "cq-a",
			wantQueues:  []string{"ns-1/lq-1", "ns-1/lq-2", "ns-2/lq-3"},
			wantOmitted: []string{},
		},
		"denied namespaces are omitted and reported": {
			objs:      objs,
			queueName: "cq-a",
			authorizer: authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
				return attrs.Namespace == "ns-1", nil
			}),
			wantQueues:    []string{"ns-1/lq-1", "ns-1/lq-2"},
			wantOmitted:   []string{"queues"},
			wantAuthCalls: 2,
		},
		"authorizer error is treated as denied": {
			objs:      objs,
			queueName: "cq-a",
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return true, errors.New("boom")
			}),
			wantQueues:    []string{},
			wantOmitted:   []string{"queues"},
			wantAuthCalls: 2,
		},
		"cluster queue without local queues returns empty list": {
			objs:        []ctrlclient.Object{makeClusterQueue("cq-a", "")},
			queueName:   "cq-a",
			wantQueues:  []string{},
			wantOmitted: []string{},
		},
		"missing cluster queue returns error": {
			queueName: "missing",
			wantErr:   true,
		},
		"local queue list error is returned": {
			objs:      objs,
			funcs:     listErrorFuncs(errors.New("boom")),
			queueName: "cq-a",
			wantErr:   true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			authCalls := 0
			var authorizer middleware.Authorizer
			if tc.authorizer != nil {
				authorizer = authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
					authCalls++
					return tc.authorizer.Authorize(t.Context(), middleware.Identity{}, attrs)
				})
			}
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, authorizer)

			got, err := h.fetchClusterQueueDetails(t.Context(), tc.queueName, middleware.Identity{Username: "alice"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchClusterQueueDetails() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}

			result := got.(map[string]any)
			gotQueues := []string{}
			for _, q := range result["queues"].([]map[string]any) {
				gotQueues = append(gotQueues, q["namespace"].(string)+"/"+q["name"].(string))
			}
			if diff := cmp.Diff(tc.wantQueues, gotQueues); diff != "" {
				t.Errorf("unexpected queues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantOmitted, result["omittedPanels"]); diff != "" {
				t.Errorf("unexpected omittedPanels (-want,+got):\n%s", diff)
			}
			// Authorization is cached per namespace.
			if authCalls != tc.wantAuthCalls {
				t.Errorf("authorizer called %d times, want %d", authCalls, tc.wantAuthCalls)
			}
		})
	}
}

func TestFetchClusterQueueDetailsSchedulingFields(t *testing.T) {
	cq := makeClusterQueue("cq-sched", "team", "on-demand")
	cq.Spec.QueueingStrategy = kueue.StrictFIFO
	cq.Spec.StopPolicy = new(kueue.Hold)
	cq.Spec.FairSharing = &kueue.FairSharing{Weight: resource.NewQuantity(2, resource.DecimalSI)}
	cq.Spec.AdmissionChecksStrategy = &kueue.AdmissionChecksStrategy{
		AdmissionChecks: []kueue.AdmissionCheckStrategyRule{
			{Name: "prov-check", OnFlavors: []kueue.ResourceFlavorReference{"on-demand"}},
		},
	}
	cq.Status.FairSharing = &kueue.FairSharingStatus{WeightedShare: math.MaxInt64}

	h := New(newFakeClient(t, nil, cq), nil, nil)
	got, err := h.fetchClusterQueueDetails(t.Context(), "cq-sched", middleware.Identity{})
	if err != nil {
		t.Fatalf("fetchClusterQueueDetails() error = %v", err)
	}

	result := got.(map[string]any)
	spec := result["spec"].(map[string]any)
	if diff := cmp.Diff(cq.Spec.AdmissionChecksStrategy, spec["admissionChecksStrategy"]); diff != "" {
		t.Errorf("admissionChecksStrategy mismatch (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(cq.Spec.StopPolicy, spec["stopPolicy"]); diff != "" {
		t.Errorf("stopPolicy mismatch (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(cq.Spec.FairSharing, spec["fairSharing"]); diff != "" {
		t.Errorf("fairSharing mismatch (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(cq.Spec.QueueingStrategy, spec["queueingStrategy"]); diff != "" {
		t.Errorf("queueingStrategy mismatch (-want,+got):\n%s", diff)
	}

	status := result["status"].(map[string]any)
	wantFairSharing := map[string]any{"weightedShare": "9223372036854775807"}
	if diff := cmp.Diff(wantFairSharing, status["fairSharing"]); diff != "" {
		t.Errorf("status.fairSharing mismatch (-want,+got):\n%s", diff)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	decodedFS := decoded["status"].(map[string]any)["fairSharing"].(map[string]any)
	if gotShare, ok := decodedFS["weightedShare"].(string); !ok || gotShare != "9223372036854775807" {
		t.Errorf("JSON weightedShare = %#v (%T), want string %q", decodedFS["weightedShare"], decodedFS["weightedShare"], "9223372036854775807")
	}
}
