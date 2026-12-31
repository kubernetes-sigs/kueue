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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/go-cmp/cmp"
	"github.com/gorilla/websocket"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func TestDashboardPaginationQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	objects := make([]ctrlclient.Object, 0, 101)
	for i := range 101 {
		workload := makeDashboardWorkload(fmt.Sprintf("wl-%03d", i), "ns", fmt.Sprintf("uid-%d", i), fmt.Sprintf("job-%d", i))
		workload.CreationTimestamp = metav1.NewTime(time.Unix(int64(i), 0))
		switch i {
		case 96, 97, 98:
			workload.Spec.QueueName = "training"
			workload.Status.Admission = &kueue.Admission{ClusterQueue: "cpu"}
			workload.Status.Conditions = []metav1.Condition{{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue}}
			if i >= 97 {
				workload.Status.Conditions = append(workload.Status.Conditions, metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue})
			}
			if i == 98 {
				workload.Status.Conditions = append(workload.Status.Conditions, metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue})
			}
		case 99, 100:
			workload.OwnerReferences = []metav1.OwnerReference{{Kind: "RayJob", Name: "train"}}
			workload.Spec.QueueName = "batch"
			workload.Status.Admission = &kueue.Admission{ClusterQueue: "gpu"}
			workload.Status.Conditions = []metav1.Condition{{Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue}}
		}
		objects = append(objects, &workload)
	}
	router := gin.New()
	New(newFakeClient(t, nil, objects...), nil, nil).InitializeWebSocketRoutes(router)
	server := httptest.NewServer(router)
	defer server.Close()

	cases := map[string]struct {
		query     string
		want      *dashboardPagination
		wantError string
		wantFirst string
	}{
		"legacy":          {query: "namespace=ns"},
		"default size":    {query: "page=2", want: &dashboardPagination{Page: 2, PageSize: 25, TotalCount: 101}},
		"default page":    {query: "pageSize=50", want: &dashboardPagination{PageSize: 50, TotalCount: 101}},
		"both":            {query: "page=1&pageSize=100", want: &dashboardPagination{Page: 1, PageSize: 100, TotalCount: 101}},
		"newest globally": {query: "pageSize=1", want: &dashboardPagination{PageSize: 1, TotalCount: 101}, wantFirst: "wl-100"},
		"workload name":   {query: "page=0&search=WL-042", want: &dashboardPagination{PageSize: 25, TotalCount: 1}, wantFirst: "wl-042"},
		"owner":           {query: "page=0&search=rayjob%2Ftrain", want: &dashboardPagination{PageSize: 25, TotalCount: 2}, wantFirst: "wl-100"},
		"local queue":     {query: "page=0&localQueue=batch", want: &dashboardPagination{PageSize: 25, TotalCount: 2}, wantFirst: "wl-100"},
		"cluster queue":   {query: "page=0&clusterQueue=gpu", want: &dashboardPagination{PageSize: 25, TotalCount: 2}, wantFirst: "wl-100"},
		"preempted":       {query: "page=0&preempted=true", want: &dashboardPagination{PageSize: 25, TotalCount: 2}, wantFirst: "wl-100"},
		"pending":         {query: "page=0&status=Pending", want: &dashboardPagination{PageSize: 25, TotalCount: 98}, wantFirst: "wl-100"},
		"quota reserved":  {query: "page=0&status=QuotaReserved", want: &dashboardPagination{PageSize: 25, TotalCount: 1}, wantFirst: "wl-096"},
		"admitted":        {query: "page=0&status=Admitted", want: &dashboardPagination{PageSize: 25, TotalCount: 1}, wantFirst: "wl-097"},
		"finished":        {query: "page=0&status=Finished", want: &dashboardPagination{PageSize: 25, TotalCount: 1}, wantFirst: "wl-098"},
		"combined filters before paging": {
			query:     "pageSize=1&page=1&search=RAYJOB%2FTRAIN&localQueue=batch&clusterQueue=gpu&status=Pending&preempted=true",
			want:      &dashboardPagination{Page: 1, PageSize: 1, TotalCount: 2},
			wantFirst: "wl-099",
		},
		"no matching rows":  {query: "page=2&search=missing", want: &dashboardPagination{PageSize: 25}},
		"unknown status":    {query: "page=0&status=Running", wantError: "status must be Pending, QuotaReserved, Admitted, or Finished"},
		"invalid preempted": {query: "page=0&preempted=perhaps", wantError: "preempted must be true or false"},
		"empty page":        {query: "page=", wantError: "page must be a non-negative integer"},
		"empty size":        {query: "pageSize=", wantError: "pageSize must be a non-negative integer"},
		"negative page":     {query: "page=-1", wantError: "page must be a non-negative integer"},
		"negative size":     {query: "pageSize=-1", wantError: "pageSize must be a non-negative integer"},
		"zero size":         {query: "pageSize=0", wantError: "pageSize must be between 1 and 100"},
		"oversized":         {query: "pageSize=101", wantError: "pageSize must be between 1 and 100"},
		"fractional":        {query: "page=1.5", wantError: "page must be a non-negative integer"},
		"not integer":       {query: "page=abc", wantError: "page must be a non-negative integer"},
		"overflow":          {query: "page=99999999999999999999", wantError: "page must be a non-negative integer"},
		"duplicate page":    {query: "page=0&page=1", wantError: "page must be supplied once"},
		"duplicate size":    {query: "pageSize=25&pageSize=50", wantError: "pageSize must be supplied once"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			endpoint := "/ws/workloads/dashboard?" + tc.query
			if tc.wantError != "" {
				response, err := http.Get(server.URL + endpoint)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				var body struct {
					Error string `json:"error"`
				}
				if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusBadRequest || body.Error != tc.wantError {
					t.Fatalf("HTTP rejection = %d %+v, want 400 %q", response.StatusCode, body, tc.wantError)
				}
			}
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+endpoint, nil)
			if response != nil {
				defer response.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(testTimeout))
			if tc.wantError != "" {
				_, _, err := conn.ReadMessage()
				var closeError *websocket.CloseError
				if !errors.As(err, &closeError) || closeError.Code != middleware.WSCloseBadRequest || closeError.Text != tc.wantError {
					t.Fatalf("WebSocket rejection = %v, want code %d and %q", err, middleware.WSCloseBadRequest, tc.wantError)
				}
				return
			}
			var result struct {
				Workloads struct {
					Pagination    *dashboardPagination `json:"pagination"`
					Items         []kueue.Workload     `json:"items"`
					FilterOptions workloadFilterOptions
					TotalCount    int
				} `json:"workloads"`
			}
			if err := conn.ReadJSON(&result); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, result.Workloads.Pagination); diff != "" {
				t.Errorf("unexpected pagination (-want,+got):\n%s", diff)
			}
			wantCount := 101
			if tc.want != nil {
				wantCount = min(tc.want.PageSize, tc.want.TotalCount-tc.want.Page*tc.want.PageSize)
			}
			if tc.want != nil {
				if result.Workloads.TotalCount != 101 {
					t.Errorf("namespace total = %d, want 101", result.Workloads.TotalCount)
				}
				wantOptions := workloadFilterOptions{LocalQueues: []string{"batch", "training"}, ClusterQueues: []string{"cpu", "gpu"}}
				if diff := cmp.Diff(wantOptions, result.Workloads.FilterOptions); diff != "" {
					t.Errorf("unexpected filter options (-want,+got):\n%s", diff)
				}
			}
			if tc.wantFirst != "" && (len(result.Workloads.Items) == 0 || result.Workloads.Items[0].Name != tc.wantFirst) {
				t.Errorf("first row should be %s", tc.wantFirst)
			}
			if len(result.Workloads.Items) != wantCount {
				t.Errorf("got %d rows, want %d", len(result.Workloads.Items), wantCount)
			}
		})
	}
}

func TestDashboardPagination(t *testing.T) {
	finished := makeDashboardWorkload("a", "ns-a", "a1", "job-a")
	finished.Status.Conditions = []metav1.Condition{{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue}}
	cases := map[string]struct {
		namespace    string
		pagination   *dashboardPagination
		wantNames    []string
		wantPage     int
		wantTotal    int
		wantFinished int
	}{
		"first":        {pagination: &dashboardPagination{PageSize: 2}, wantNames: []string{"ns-a/a", "ns-a/z"}, wantTotal: 3, wantFinished: 1},
		"last":         {pagination: &dashboardPagination{Page: 1, PageSize: 2}, wantNames: []string{"ns-b/a"}, wantPage: 1, wantTotal: 3, wantFinished: 1},
		"past last":    {pagination: &dashboardPagination{Page: 99, PageSize: 2}, wantNames: []string{"ns-b/a"}, wantPage: 1, wantTotal: 3, wantFinished: 1},
		"max int page": {pagination: &dashboardPagination{Page: int(^uint(0) >> 1), PageSize: 2}, wantNames: []string{"ns-b/a"}, wantPage: 1, wantTotal: 3, wantFinished: 1},
		"namespace":    {namespace: "ns-a", pagination: &dashboardPagination{PageSize: 1}, wantNames: []string{"ns-a/a"}, wantTotal: 2, wantFinished: 1},
		"empty":        {namespace: "missing", pagination: &dashboardPagination{Page: 10, PageSize: 2}, wantNames: []string{}},
		"legacy":       {wantNames: []string{"ns-b/a", "ns-a/z", "ns-a/a"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client := &fakeDashboardClient{workloads: []kueue.Workload{
				makeDashboardWorkload("a", "ns-b", "b1", "job-b"),
				makeDashboardWorkload("z", "ns-a", "a2", "job-z"),
				finished,
			}}
			h := &Handlers{client: client}
			data, _, err := h.fetchWorkloadsDashboardData(t.Context(), tc.namespace, middleware.Identity{}, tc.pagination, workloadFilters{})
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			pageNamespaces := map[string]int{}
			for _, wl := range dashboardWorkloadItems(t, data) {
				names = append(names, wl.Namespace+"/"+wl.Name)
				pageNamespaces[wl.Namespace] = 1
			}
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("unexpected names (-want,+got):\n%s", diff)
			}
			if len(pageNamespaces) > 0 {
				if diff := cmp.Diff(pageNamespaces, client.podListCallsByNamespace); diff != "" {
					t.Errorf("unexpected pod queries (-want,+got):\n%s", diff)
				}
			} else if len(client.podListCallsByNamespace) != 0 {
				t.Error("empty page queried pods")
			}
			result := data.(map[string]any)
			if tc.pagination == nil {
				if _, exists := result["pagination"]; exists {
					t.Error("legacy response includes pagination")
				}
				if len(result["workloads_by_uid"].(map[types.UID]string)) != 3 {
					t.Error("legacy UID map is incomplete")
				}
				return
			}
			want := &dashboardPagination{Page: tc.wantPage, PageSize: tc.pagination.PageSize, TotalCount: tc.wantTotal}
			if diff := cmp.Diff(want, result["pagination"]); diff != "" {
				t.Errorf("unexpected pagination (-want,+got):\n%s", diff)
			}
			if result["finishedCount"] != tc.wantFinished {
				t.Errorf("finished count = %v, want %d", result["finishedCount"], tc.wantFinished)
			}
		})
	}
}

func TestPaginatedDashboardLinksOffPagePreemptor(t *testing.T) {
	victim := makeDashboardWorkload("victim", "ns-a", "abc-1", "job-victim")
	victim.Status.Conditions = []metav1.Condition{{Type: "Evicted", Reason: "Preempted", Status: metav1.ConditionTrue, Message: "Preempted (UID: abc-2, JobUID: abc-3)"}}
	client := &fakeDashboardClient{workloads: []kueue.Workload{
		victim,
		makeDashboardWorkload("preemptor", "ns-b", "abc-2", "job-preemptor"),
		makeDashboardWorkload("unrelated", "ns-b", "abc-3", "job-unrelated"),
	}}
	data, _, err := (&Handlers{client: client}).fetchWorkloadsDashboardData(t.Context(), "", middleware.Identity{}, &dashboardPagination{PageSize: 1}, workloadFilters{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[types.UID]string{"abc-1": "ns-a/victim", "abc-2": "ns-b/preemptor"}
	if diff := cmp.Diff(want, data.(map[string]any)["workloads_by_uid"]); diff != "" {
		t.Errorf("unexpected links (-want,+got):\n%s", diff)
	}
	data, _, err = (&Handlers{client: client}).fetchWorkloadsDashboardData(t.Context(), "ns-a", middleware.Identity{}, &dashboardPagination{PageSize: 1}, workloadFilters{})
	if err != nil {
		t.Fatal(err)
	}
	want = map[types.UID]string{"abc-1": "ns-a/victim"}
	if diff := cmp.Diff(want, data.(map[string]any)["workloads_by_uid"]); diff != "" {
		t.Errorf("namespace filter leaked a preemptor link (-want,+got):\n%s", diff)
	}
}

func BenchmarkDashboardPagination(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		for _, paginated := range []bool{false, true} {
			b.Run(fmt.Sprintf("workloads=%d/paginated=%t", count, paginated), func(b *testing.B) {
				client := &fakeDashboardClient{}
				for i := range count {
					client.workloads = append(client.workloads, makeDashboardWorkload(fmt.Sprintf("wl-%05d", i), "ns", fmt.Sprintf("uid-%d", i), fmt.Sprintf("job-%d", i)))
				}
				h := &Handlers{client: client}
				var pagination *dashboardPagination
				if paginated {
					pagination = &dashboardPagination{PageSize: 25}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					data, _, err := h.fetchWorkloadsDashboardData(b.Context(), "", middleware.Identity{}, pagination, workloadFilters{})
					if err != nil {
						b.Fatal(err)
					}
					body, err := json.Marshal(data)
					if err != nil {
						b.Fatal(err)
					}
					b.ReportMetric(float64(len(body)), "response-bytes")
				}
			})
		}
	}
}

func TestPaginatedDashboardOmitsUnauthorizedPods(t *testing.T) {
	client := &fakeDashboardClient{workloads: []kueue.Workload{makeDashboardWorkload("wl", "ns", "uid", "job")}}
	h := &Handlers{client: client, authorizer: authorizerFunc(func(attrs authorizationv1.ResourceAttributes) (bool, error) {
		return attrs.Resource != "pods", nil
	})}
	data, omitted, err := h.fetchWorkloadsDashboardData(t.Context(), "ns", middleware.Identity{}, &dashboardPagination{PageSize: 25}, workloadFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if !omitted {
		t.Error("expected pods to be marked omitted")
	}
	if len(client.podListCallsByNamespace) != 0 {
		t.Error("queried unauthorized pods")
	}
	if len(dashboardWorkloadItems(t, data)) != 1 {
		t.Error("pod authorization incorrectly hides workload")
	}
}

func TestDashboardPaginationLiveUpdates(t *testing.T) {
	first := makeDashboardWorkload("a", "ns", "uid-a", "job-a")
	last := makeDashboardWorkload("b", "ns", "uid-b", "job-b")
	client := newFakeClient(t, nil, &first, &last).(fakeReaderClient)
	writer := client.Reader.(ctrlclient.Client)
	informer := client.informer.(*mockInformer)
	informer.handlersRegistered = make(chan struct{}, 5)
	router := gin.New()
	New(client, nil, nil).InitializeWebSocketRoutes(router)
	server := httptest.NewServer(router)
	defer server.Close()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/workloads/dashboard?page=1&pageSize=1", nil)
	if response != nil {
		defer response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	readPage := func(wantName string, wantPage, wantTotal, wantFinished int) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(testTimeout))
		var result struct {
			Workloads struct {
				Items         []struct{ Metadata struct{ Name string } }
				Pagination    dashboardPagination
				FinishedCount int
			}
		}
		if err := conn.ReadJSON(&result); err != nil {
			t.Fatal(err)
		}
		if len(result.Workloads.Items) != 1 || result.Workloads.Items[0].Metadata.Name != wantName {
			t.Fatalf("unexpected page items: %+v", result.Workloads.Items)
		}
		want := dashboardPagination{Page: wantPage, PageSize: 1, TotalCount: wantTotal}
		if diff := cmp.Diff(want, result.Workloads.Pagination); diff != "" {
			t.Errorf("unexpected pagination (-want,+got):\n%s", diff)
		}
		if result.Workloads.FinishedCount != wantFinished {
			t.Errorf("finished count = %d, want %d", result.Workloads.FinishedCount, wantFinished)
		}
	}
	readPage("b", 1, 2, 0)
	for range 5 {
		select {
		case <-informer.handlersRegistered:
		case <-time.After(testTimeout):
			t.Fatal("informer registrations were not installed")
		}
	}
	if err := writer.Delete(t.Context(), &last); err != nil {
		t.Fatal(err)
	}
	informer.triggerAdd(&last)
	readPage("a", 0, 1, 0)
	added := makeDashboardWorkload("c", "ns", "uid-c", "job-c")
	added.Status.Conditions = []metav1.Condition{{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue}}
	if err := writer.Create(t.Context(), &added); err != nil {
		t.Fatal(err)
	}
	informer.triggerAdd(&added)
	// The request stays on page 1 even after its earlier response was clamped.
	readPage("c", 1, 2, 1)
}

func TestDashboardPreemptionsIncludeOtherPages(t *testing.T) {
	visible := makeDashboardWorkload("a", "ns-a", "uid-a", "job-a")
	victim := makeDashboardWorkload("b", "ns-a", "uid-b", "job-b")
	victim.Status.Conditions = []metav1.Condition{{Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue, Reason: "InClusterQueue", LastTransitionTime: metav1.Now()}}
	otherNamespace := makeDashboardWorkload("c", "ns-b", "uid-c", "job-c")
	otherNamespace.Status.Conditions = victim.Status.Conditions
	client := &fakeDashboardClient{workloads: []kueue.Workload{visible, victim, otherNamespace}}
	data, _, err := (&Handlers{client: client}).fetchWorkloadsDashboardData(t.Context(), "ns-a", middleware.Identity{}, &dashboardPagination{PageSize: 1}, workloadFilters{})
	if err != nil {
		t.Fatal(err)
	}
	items := dashboardWorkloadItems(t, data)
	if len(items) != 1 || items[0].Name != "a" {
		t.Fatalf("unexpected visible page: %+v", items)
	}
	want := []dashboardPreemption{{UID: victim.UID, Name: victim.Name, Namespace: victim.Namespace, Reason: "InClusterQueue", LastTransitionTime: victim.Status.Conditions[0].LastTransitionTime}}
	if diff := cmp.Diff(want, data.(map[string]any)["preemptions"]); diff != "" {
		t.Errorf("unexpected preemptions (-want,+got):\n%s", diff)
	}
}
