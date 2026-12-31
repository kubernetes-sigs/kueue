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
	"net"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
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
		makeClusterQueue("cq-a", "team"),
		makeLocalQueue("ns-1", "lq-1", "cq-a"),
		makeLocalQueue("ns-1", "lq-2", "cq-a"),
		makeLocalQueue("ns-2", "lq-3", "cq-a"),
		makeLocalQueue("ns-3", "lq-other", "cq-b"),
	}

	labels := map[string]string{"pool": "gpu"}
	taints := []corev1.Taint{{Key: "dedicated", Value: "training", Effect: corev1.TaintEffectNoSchedule}}
	training := makeResourceFlavor("training", labels)
	training.Spec.NodeTaints = taints
	allowGet := authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) { return true, nil })
	tests := map[string]struct {
		objs             []ctrlclient.Object
		flavorObjs       []ctrlclient.Object
		funcs            *interceptor.Funcs
		authorizer       middleware.Authorizer
		queueName        string
		wantQueues       []string
		wantOmitted      []string
		wantAuthCalls    int
		wantPlacement    map[string]flavorPlacement
		wantFlavorChecks []authorizationv1.ResourceAttributes
		wantFlavorReads  []string
		slowFlavor       string
		wantRetry        bool
		wantErr          bool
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
		"read placement only once per referenced flavor": {
			objs:             []ctrlclient.Object{makeClusterQueue("cq-a", "", "training", "training")},
			flavorObjs:       []ctrlclient.Object{training, makeResourceFlavor("other", labels)},
			authorizer:       allowGet,
			queueName:        "cq-a",
			wantQueues:       []string{},
			wantOmitted:      []string{},
			wantPlacement:    map[string]flavorPlacement{"training": {NodeLabels: labels, NodeTaints: taints}},
			wantFlavorChecks: []authorizationv1.ResourceAttributes{middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training")},
			wantFlavorReads:  []string{"training"},
		},
		"denied flavor is not read": {
			objs:             []ctrlclient.Object{makeClusterQueue("cq-a", "", "training")},
			flavorObjs:       []ctrlclient.Object{training},
			authorizer:       authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) { return false, nil }),
			queueName:        "cq-a",
			wantQueues:       []string{},
			wantOmitted:      []string{"flavorPlacement"},
			wantFlavorChecks: []authorizationv1.ResourceAttributes{middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training")},
		},
		"missing flavor does not hide queue": {
			objs:             []ctrlclient.Object{makeClusterQueue("cq-a", "", "missing")},
			authorizer:       allowGet,
			queueName:        "cq-a",
			wantQueues:       []string{},
			wantOmitted:      []string{"flavorPlacement"},
			wantFlavorChecks: []authorizationv1.ResourceAttributes{middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "missing")},
			wantFlavorReads:  []string{"missing"},
		},
		"flavor authorization error omits placement without reading": {
			objs:             []ctrlclient.Object{makeClusterQueue("cq-a", "", "training")},
			flavorObjs:       []ctrlclient.Object{training},
			authorizer:       authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) { return true, errors.New("SAR failed") }),
			queueName:        "cq-a",
			wantQueues:       []string{},
			wantOmitted:      []string{"flavorPlacement"},
			wantRetry:        true,
			wantFlavorChecks: []authorizationv1.ResourceAttributes{middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training")},
		},
		"unavailable flavor does not hide placement of another flavor": {
			objs:          []ctrlclient.Object{makeClusterQueue("cq-a", "", "missing", "training")},
			flavorObjs:    []ctrlclient.Object{training},
			authorizer:    allowGet,
			queueName:     "cq-a",
			wantQueues:    []string{},
			wantOmitted:   []string{"flavorPlacement"},
			wantPlacement: map[string]flavorPlacement{"training": {NodeLabels: labels, NodeTaints: taints}},
			wantFlavorChecks: []authorizationv1.ResourceAttributes{
				middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "missing"),
				middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training"),
			},
			wantFlavorReads: []string{"missing", "training"},
		},
		"deadline preserves quota and previously read placement": {
			objs:          []ctrlclient.Object{makeClusterQueue("cq-a", "", "training", "slow", "later")},
			flavorObjs:    []ctrlclient.Object{training},
			authorizer:    allowGet,
			queueName:     "cq-a",
			wantQueues:    []string{},
			wantOmitted:   []string{"flavorPlacement"},
			wantPlacement: map[string]flavorPlacement{"training": {NodeLabels: labels, NodeTaints: taints}},
			slowFlavor:    "slow",
			wantFlavorChecks: []authorizationv1.ResourceAttributes{
				middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training"),
				middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "slow"),
			},
			wantFlavorReads: []string{"training", "slow"},
			wantRetry:       true,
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
			var flavorChecks []authorizationv1.ResourceAttributes
			var authorizer middleware.Authorizer
			if tc.authorizer != nil {
				authorizer = authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
					if attrs.Resource == ResourceFlavorsGVR().Resource {
						flavorChecks = append(flavorChecks, attrs)
					} else {
						authCalls++
					}
					return tc.authorizer.Authorize(t.Context(), middleware.Identity{}, attrs)
				})
			}
			var flavorReads []string
			var placementDeadline time.Time
			direct := newFakeClient(t, &interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					flavorReads = append(flavorReads, key.Name)
					if tc.slowFlavor != "" {
						deadline, ok := ctx.Deadline()
						if !ok || (!placementDeadline.IsZero() && !deadline.Equal(placementDeadline)) {
							t.Error("flavor reads did not share one placement deadline")
							return errors.New("no shared deadline")
						}
						placementDeadline = deadline
						if key.Name == tc.slowFlavor {
							<-ctx.Done()
							return ctx.Err()
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}, tc.flavorObjs...)
			h := New(&client{Reader: newFakeClient(t, tc.funcs, tc.objs...), apiReader: direct}, nil, authorizer)
			if tc.slowFlavor != "" {
				h.flavorLookupTimeout = 50 * time.Millisecond
			}

			result, retry, err := h.fetchClusterQueueDetails(t.Context(), tc.queueName, middleware.Identity{Username: "alice"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchClusterQueueDetails() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}

			if tc.slowFlavor != "" {
				gotGroups := result["spec"].(map[string]any)["resourceGroups"]
				if diff := cmp.Diff(convertResourceGroups(tc.objs[0].(*kueue.ClusterQueue).Spec.ResourceGroups), gotGroups); diff != "" {
					t.Errorf("resource groups after placement timeout (-want,+got):\n%s", diff)
				}
			}
			if retry != tc.wantRetry {
				t.Errorf("retry = %v, want %v", retry, tc.wantRetry)
			}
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
			if diff := cmp.Diff(tc.wantPlacement, result["flavorPlacement"], cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("placement (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFlavorChecks, flavorChecks); diff != "" {
				t.Errorf("flavor authorization checks (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFlavorReads, flavorReads); diff != "" {
				t.Errorf("named API reads (-want,+got):\n%s", diff)
			}
			// LocalQueue authorization is cached per namespace.
			if authCalls != tc.wantAuthCalls {
				t.Errorf("authorizer called %d times, want %d", authCalls, tc.wantAuthCalls)
			}
		})
	}
}

func TestClusterQueueRefreshesFlavorPlacementWithoutWatch(t *testing.T) {
	flavor := makeResourceFlavor("training", map[string]string{"pool": "old"})
	cq := makeClusterQueue("cq-a", "", flavor.Name)
	c := newFakeClient(t, nil, cq, flavor).(fakeReaderClient)
	h := New(c, nil, authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
		return attrs.Resource == ClusterQueuesGVR().Resource || attrs == middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", "training"), nil
	}))
	h.flavorRefreshInterval = 50 * time.Millisecond
	conn := dialWebSocketRoute(t, h, "/ws/cluster-queue/cq-a")
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	var result struct{ FlavorPlacement map[string]flavorPlacement }
	if err := conn.ReadJSON(&result); err != nil {
		t.Fatal(err)
	}
	if got := result.FlavorPlacement["training"].NodeLabels["pool"]; got != "old" {
		t.Fatalf("initial pool = %q, want old", got)
	}
	writer := c.Reader.(ctrlclient.Client)
	if err := writer.Get(t.Context(), ctrlclient.ObjectKeyFromObject(flavor), flavor); err != nil {
		t.Fatal(err)
	}
	flavor.Spec.NodeLabels["pool"] = "new"
	if err := writer.Update(t.Context(), flavor); err != nil {
		t.Fatal(err)
	}
	// The fake client emits no informer events for the edit.
	for result.FlavorPlacement["training"].NodeLabels["pool"] != "new" {
		if err := conn.ReadJSON(&result); err != nil {
			t.Fatalf("waiting for updated placement: %v", err)
		}
	}
}

func TestClusterQueueRetriesTransientPlacement(t *testing.T) {
	for name, tc := range map[string]struct {
		failures      int
		informerAfter int
		wantPlacement []bool
	}{
		"recovers after a timeout and stops polling": {failures: 1, wantPlacement: []bool{false, true}},
		"stops retrying persistent timeouts":         {failures: maxPlacementRetries + 2, wantPlacement: make([]bool, maxPlacementRetries+1)},
		"a new informer event can restart exhausted retries": {
			failures:      maxPlacementRetries + 2,
			informerAfter: maxPlacementRetries + 1,
			wantPlacement: append(make([]bool, maxPlacementRetries+2), true),
		},
	} {
		t.Run(name, func(t *testing.T) {
			flavor := makeResourceFlavor("training", map[string]string{"pool": "gpu"})
			reads := 0
			c := newFakeClient(t, &interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if _, ok := obj.(*kueue.ResourceFlavor); ok {
						reads++
						if reads <= tc.failures {
							return context.DeadlineExceeded
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}, makeClusterQueue("cq-a", "", flavor.Name), flavor)
			h := New(c, nil, authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) { return true, nil }))
			h.flavorRefreshInterval = 20 * time.Millisecond
			conn := dialWebSocketRoute(t, h, "/ws/cluster-queue/cq-a")
			if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
				t.Fatal(err)
			}
			for i, want := range tc.wantPlacement {
				if i > 0 && i == tc.informerAfter {
					c.(fakeReaderClient).informer.(*mockInformer).triggerAdd(flavor)
				}
				var result struct {
					FlavorPlacement map[string]flavorPlacement
					OmittedPanels   []string
				}
				if err := conn.ReadJSON(&result); err != nil {
					t.Fatalf("snapshot %d: %v", i, err)
				}
				if _, ok := result.FlavorPlacement["training"]; ok != want {
					t.Fatalf("snapshot %d has placement = %v, want %v", i, ok, want)
				}
				if slices.Contains(result.OmittedPanels, "flavorPlacement") == want {
					t.Fatalf("snapshot %d omitted panels = %v, want placement present = %v", i, result.OmittedPanels, want)
				}
			}
			if err := conn.SetReadDeadline(time.Now().Add(5 * h.flavorRefreshInterval)); err != nil {
				t.Fatal(err)
			}
			var netErr net.Error
			if _, _, err := conn.ReadMessage(); !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("expected the watch-capable socket to go idle; ReadMessage error = %v", err)
			}
		})
	}
}
