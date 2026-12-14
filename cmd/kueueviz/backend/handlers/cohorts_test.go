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
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func makeCohort(name, parent string) *kueue.Cohort {
	return &kueue.Cohort{
		Name: name,
		Spec: kueue.CohortSpec{
			ParentName: kueue.CohortReference(parent),
		},
	}
}

func TestFetchCohorts(t *testing.T) {
	objs := []ctrlclient.Object{
		makeCohort("root", ""),
		makeCohort("team", "root"),
		makeClusterQueue("cq-a", "team"),
		makeClusterQueue("cq-b", "team"),
		makeClusterQueue("cq-no-cohort", ""),
	}

	tests := map[string]struct {
		objs       []ctrlclient.Object
		funcs      *interceptor.Funcs
		authorizer middleware.Authorizer
		want       []map[string]any
		// wantErr is set when listing cohorts fails.
		wantErr bool
	}{
		"no cohorts returns empty list": {
			want: []map[string]any{},
		},
		"cluster queues are grouped under their cohort": {
			objs: objs,
			want: []map[string]any{
				{
					"name":          "root",
					"clusterQueues": []map[string]any{},
				},
				{
					"name":          "team",
					"parentName":    "root",
					"clusterQueues": []map[string]any{{"name": "cq-a"}, {"name": "cq-b"}},
				},
			},
		},
		"cluster queue list error still returns cohorts": {
			objs: objs,
			funcs: &interceptor.Funcs{
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					if _, ok := list.(*kueue.ClusterQueueList); ok {
						return errors.New("boom")
					}
					return c.List(ctx, list, opts...)
				},
			},
			want: []map[string]any{
				{
					"name":          "root",
					"clusterQueues": []map[string]any{},
				},
				{
					"name":          "team",
					"parentName":    "root",
					"clusterQueues": []map[string]any{},
				},
			},
		},
		"allowed cluster queue access keeps cluster queue names": {
			objs: objs,
			authorizer: authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
				return attrs.Verb == "list" && attrs.Resource == ClusterQueuesGVR().Resource, nil
			}),
			want: []map[string]any{
				{
					"name":          "root",
					"clusterQueues": []map[string]any{},
				},
				{
					"name":          "team",
					"parentName":    "root",
					"clusterQueues": []map[string]any{{"name": "cq-a"}, {"name": "cq-b"}},
				},
			},
		},
		"denied cluster queue access omits cluster queues": {
			objs: objs,
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			want: []map[string]any{
				{
					"name": "root",
				},
				{
					"name":       "team",
					"parentName": "root",
				},
			},
		},
		"authorizer error is treated as denied": {
			objs: objs,
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return true, errors.New("boom")
			}),
			want: []map[string]any{
				{
					"name": "root",
				},
				{
					"name":       "team",
					"parentName": "root",
				},
			},
		},
		"implicit cohorts from cluster queues and parents are listed": {
			objs: []ctrlclient.Object{
				makeCohort("team", "org"),
				makeClusterQueue("cq-a", "team"),
				makeClusterQueue("cq-b", "other"),
			},
			want: []map[string]any{
				{
					"name":          "team",
					"parentName":    "org",
					"clusterQueues": []map[string]any{{"name": "cq-a"}},
				},
				{
					"name":          "org",
					"clusterQueues": []map[string]any{},
				},
				{
					"name":          "other",
					"clusterQueues": []map[string]any{{"name": "cq-b"}},
				},
			},
		},
		"denied cluster queue access lists only implicit parents": {
			objs: []ctrlclient.Object{
				makeCohort("team", "org"),
				makeClusterQueue("cq-b", "other"),
			},
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			want: []map[string]any{
				{
					"name":       "team",
					"parentName": "org",
				},
				{
					"name": "org",
				},
			},
		},
		"cohort list error is returned": {
			objs:    objs,
			funcs:   listErrorFuncs(errors.New("boom")),
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, tc.authorizer)

			got, err := h.fetchCohorts(t.Context(), middleware.Identity{Username: "alice"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchCohorts() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if diff := cmp.Diff(tc.want, got.([]map[string]any)); diff != "" {
				t.Errorf("unexpected cohorts (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFetchCohortDetails(t *testing.T) {
	errList := apierrors.NewInternalError(errors.New("boom"))
	objs := []ctrlclient.Object{
		makeCohort("team", ""),
		makeClusterQueue("cq-a", "team"),
		makeClusterQueue("cq-b", "other"),
	}

	tests := map[string]struct {
		objs        []ctrlclient.Object
		funcs       *interceptor.Funcs
		authorizer  middleware.Authorizer
		cohortName  string
		wantQueues  []string
		wantOmitted []string
		wantErr     error
	}{
		"without authorizer lists cluster queues of the cohort": {
			objs:        objs,
			cohortName:  "team",
			wantQueues:  []string{"cq-a"},
			wantOmitted: []string{},
		},
		"denied cluster queue access omits the panel": {
			objs:       objs,
			cohortName: "team",
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			wantQueues:  []string{},
			wantOmitted: []string{"clusterQueues"},
		},
		"authorizer error is treated as denied": {
			objs:       objs,
			cohortName: "team",
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return true, errors.New("boom")
			}),
			wantQueues:  []string{},
			wantOmitted: []string{"clusterQueues"},
		},
		"implicit cohort referenced by a cluster queue": {
			objs:        objs,
			cohortName:  "other",
			wantQueues:  []string{"cq-b"},
			wantOmitted: []string{},
		},
		"implicit cohort referenced only by a cluster queue is hidden without access": {
			objs:       objs,
			cohortName: "other",
			authorizer: authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
				return false, nil
			}),
			wantErr: apierrors.NewNotFound(kueue.Resource("cohorts"), "other"),
		},
		"implicit cohort referenced as a parent": {
			objs:        []ctrlclient.Object{makeCohort("team", "org")},
			cohortName:  "org",
			wantQueues:  []string{},
			wantOmitted: []string{},
		},
		"missing cohort returns error": {
			cohortName: "missing",
			wantErr:    apierrors.NewNotFound(kueue.Resource("cohorts"), "missing"),
		},
		"cluster queue list error is returned": {
			objs:       objs,
			funcs:      listErrorFuncs(errList),
			cohortName: "team",
			wantErr:    errList,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(newFakeClient(t, tc.funcs, tc.objs...), nil, tc.authorizer)

			got, err := h.fetchCohortDetails(t.Context(), tc.cohortName, middleware.Identity{Username: "alice"})
			if tc.wantErr != nil {
				if diff := cmp.Diff(tc.wantErr, errors.Unwrap(err)); diff != "" {
					t.Fatalf("fetchCohortDetails() error (-want,+got):\n%s", diff)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchCohortDetails() unexpected error: %v", err)
			}

			if got["cohort"] != tc.cohortName {
				t.Errorf("cohort = %v, want %q", got["cohort"], tc.cohortName)
			}
			gotQueues := []string{}
			for _, cq := range got["clusterQueues"].([]map[string]any) {
				gotQueues = append(gotQueues, cq["name"].(string))
			}
			if diff := cmp.Diff(tc.wantQueues, gotQueues); diff != "" {
				t.Errorf("unexpected cluster queues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantOmitted, got["omittedPanels"]); diff != "" {
				t.Errorf("unexpected omittedPanels (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFetchCohortDetailsImplicitCohortListsOnce(t *testing.T) {
	cqLists, cohortLists, authCalls := 0, 0, 0
	funcs := &interceptor.Funcs{
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			switch list.(type) {
			case *kueue.ClusterQueueList:
				cqLists++
			case *kueue.CohortList:
				cohortLists++
			}
			return c.List(ctx, list, opts...)
		},
	}
	authorizer := authorizerFunc(func(authorizationv1.ResourceAttributes) (bool, error) {
		authCalls++
		return true, nil
	})
	h := New(newFakeClient(t, funcs, makeClusterQueue("cq-a", "team")), nil, authorizer)

	if _, err := h.fetchCohortDetails(t.Context(), "team", middleware.Identity{Username: "alice"}); err != nil {
		t.Fatalf("fetchCohortDetails() error = %v", err)
	}
	// A ClusterQueue references the Cohort, so no Cohort list is needed.
	if cqLists != 1 || cohortLists != 0 || authCalls != 1 {
		t.Errorf("ClusterQueue lists = %d, Cohort lists = %d, authorization checks = %d, want 1, 0, 1", cqLists, cohortLists, authCalls)
	}
}
