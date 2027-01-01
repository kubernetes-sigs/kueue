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
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"kueueviz/middleware"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

type fakeDashboardClient struct {
	workloads []kueue.Workload
	pods      []corev1.Pod

	podListCallsByNamespace map[string]int
}

func (d *fakeDashboardClient) Get(_ context.Context, _ ctrlclient.ObjectKey, _ ctrlclient.Object, _ ...ctrlclient.GetOption) error {
	return nil
}

func (d *fakeDashboardClient) List(_ context.Context, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
	listOpts := &ctrlclient.ListOptions{}
	for _, opt := range opts {
		opt.ApplyToList(listOpts)
	}

	switch l := list.(type) {
	case *kueue.WorkloadList:
		for _, workload := range d.workloads {
			if listOpts.Namespace == "" || workload.Namespace == listOpts.Namespace {
				l.Items = append(l.Items, workload)
			}
		}
	case *corev1.PodList:
		if d.podListCallsByNamespace == nil {
			d.podListCallsByNamespace = make(map[string]int)
		}
		d.podListCallsByNamespace[listOpts.Namespace]++
		for _, pod := range d.pods {
			if listOpts.Namespace == "" || pod.Namespace == listOpts.Namespace {
				l.Items = append(l.Items, pod)
			}
		}
	default:
		return fmt.Errorf("unexpected list type %T", list)
	}

	return nil
}

func (d *fakeDashboardClient) GetInformerForKind(_ context.Context, _ schema.GroupVersionKind, _ ...ctrlcache.InformerGetOption) (ctrlcache.Informer, error) {
	return nil, nil
}

func TestFetchWorkloadsDashboardDataDoesNotListPodsPerWorkload(t *testing.T) {
	client := &fakeDashboardClient{
		workloads: []kueue.Workload{
			makeDashboardWorkload("wl-1", "ns-1", "wl-uid-1", "job-uid-1"),
			makeDashboardWorkload("wl-2", "ns-1", "wl-uid-2", "job-uid-2"),
		},
		pods: []corev1.Pod{
			makeDashboardPod("pod-1", "ns-1", "job-uid-1"),
			makeDashboardPod("pod-2", "ns-1", "job-uid-2"),
		},
	}
	h := &Handlers{client: client}

	_, _, err := h.fetchWorkloadsDashboardData(t.Context(), "ns-1", middleware.Identity{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// This catches the O(workloads*pods) regression: with two workloads in ns-1,
	// the old implementation listed pods once per workload and would count 2 here.
	if got := client.podListCallsByNamespace["ns-1"]; got != 1 {
		t.Fatalf("pod list calls for ns-1 = %d, want 1", got)
	}
	if got := len(client.podListCallsByNamespace); got != 1 {
		t.Fatalf("pod list namespaces = %d, want 1", got)
	}
}

func TestFetchWorkloadsDashboardDataKeepsPodsNamespaceScoped(t *testing.T) {
	client := &fakeDashboardClient{
		workloads: []kueue.Workload{
			makeDashboardWorkload("wl-1", "ns-1", "wl-uid-1", "job-uid-1"),
			makeDashboardWorkload("wl-2", "ns-2", "wl-uid-2", "job-uid-2"),
		},
		pods: []corev1.Pod{
			makeDashboardPod("pod-1", "ns-1", "job-uid-1"),
			makeDashboardPod("pod-2", "ns-2", "job-uid-1"),
			makeDashboardPod("pod-3", "ns-2", "job-uid-2"),
		},
	}
	h := &Handlers{client: client}

	got, _, err := h.fetchWorkloadsDashboardData(t.Context(), "", middleware.Identity{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if callCount := client.podListCallsByNamespace["ns-1"]; callCount != 1 {
		t.Fatalf("pod list calls for ns-1 = %d, want 1", callCount)
	}
	if callCount := client.podListCallsByNamespace["ns-2"]; callCount != 1 {
		t.Fatalf("pod list calls for ns-2 = %d, want 1", callCount)
	}

	items := dashboardWorkloadItems(t, got)
	wantPodCounts := map[string]int{
		"wl-1": 1,
		"wl-2": 1,
	}
	for _, item := range items {
		if got, want := len(item.Pods), wantPodCounts[item.Name]; got != want {
			t.Fatalf("workload %s has %d pods, want %d", item.Name, got, want)
		}
	}
}

func TestFetchWorkloadsDashboardDataSkipsPodsWithoutControllerUID(t *testing.T) {
	client := &fakeDashboardClient{
		workloads: []kueue.Workload{
			makeDashboardWorkload("wl-1", "ns-1", "wl-uid-1", "job-uid-1"),
			// Pod group Workloads have no job UID label.
			{Name: "pod-group-1", Namespace: "ns-1", UID: "wl-uid-2"},
			{Name: "pod-group-2", Namespace: "ns-1", UID: "wl-uid-3"},
		},
		pods: []corev1.Pod{
			makeDashboardPod("pod-1", "ns-1", "job-uid-1"),
			// Pods with neither a controller UID label nor a pod group name.
			{Name: "pod-group-1-0", Namespace: "ns-1"},
			{Name: "pod-group-2-0", Namespace: "ns-1"},
		},
	}
	h := &Handlers{client: client}

	got, _, err := h.fetchWorkloadsDashboardData(t.Context(), "ns-1", middleware.Identity{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	gotPodCounts := make(map[string]int)
	for _, item := range dashboardWorkloadItems(t, got) {
		gotPodCounts[item.Name] = len(item.Pods)
	}
	wantPodCounts := map[string]int{
		"wl-1":        1,
		"pod-group-1": 0,
		"pod-group-2": 0,
	}
	if diff := cmp.Diff(wantPodCounts, gotPodCounts); diff != "" {
		t.Errorf("unexpected pod counts (-want,+got):\n%s", diff)
	}
}

func TestFetchWorkloadsDashboardDataMatchesPodGroupPods(t *testing.T) {
	unrelatedPod := corev1.Pod{Name: "unrelated", Namespace: "ns-1"}

	cases := map[string]struct {
		workload kueue.Workload
		pods     []corev1.Pod
		wantPods []string
	}{
		"batch Job": {
			workload: makeDashboardWorkload("job-wl", "ns-1", "wl-uid-1", "job-uid-1"),
			pods: []corev1.Pod{
				makeDashboardPod("job-wl-0", "ns-1", "job-uid-1"),
				unrelatedPod,
			},
			wantPods: []string{"job-wl-0"},
		},
		"pod group named by label": {
			workload: kueue.Workload{Name: "group", Namespace: "ns-1", UID: "wl-uid-1"},
			pods: []corev1.Pod{
				{Name: "group-0", Namespace: "ns-1", Labels: map[string]string{"kueue.x-k8s.io/pod-group-name": "group"}},
				{Name: "group-1", Namespace: "ns-1", Labels: map[string]string{"kueue.x-k8s.io/pod-group-name": "group"}},
				unrelatedPod,
			},
			wantPods: []string{"group-0", "group-1"},
		},
		"pod group named by annotation": {
			workload: kueue.Workload{Name: "group", Namespace: "ns-1", UID: "wl-uid-1"},
			pods: []corev1.Pod{
				{Name: "group-0", Namespace: "ns-1", Annotations: map[string]string{"kueue.x-k8s.io/pod-group-name": "group"}},
				unrelatedPod,
			},
			wantPods: []string{"group-0"},
		},
		"pod group with a prebuilt Workload": {
			workload: kueue.Workload{Name: "prebuilt", Namespace: "ns-1", UID: "wl-uid-1"},
			pods: []corev1.Pod{
				{Name: "group-0", Namespace: "ns-1", Labels: map[string]string{
					"kueue.x-k8s.io/pod-group-name":         "group",
					"kueue.x-k8s.io/prebuilt-workload-name": "prebuilt",
				}},
				unrelatedPod,
			},
			wantPods: []string{"group-0"},
		},
		"pod group named like the Workload but with another prebuilt Workload": {
			workload: kueue.Workload{Name: "group", Namespace: "ns-1", UID: "wl-uid-1"},
			pods: []corev1.Pod{
				{Name: "group-0", Namespace: "ns-1", Annotations: map[string]string{
					"kueue.x-k8s.io/pod-group-name":         "group",
					"kueue.x-k8s.io/prebuilt-workload-name": "prebuilt",
				}},
				unrelatedPod,
			},
			wantPods: []string{},
		},
		"StatefulSet Workload with a job UID": {
			workload: makeDashboardWorkload("sts-wl", "ns-1", "wl-uid-1", "sts-uid-1"),
			pods: []corev1.Pod{
				{Name: "sts-0", Namespace: "ns-1", Annotations: map[string]string{"kueue.x-k8s.io/pod-group-name": "sts-wl"}},
				unrelatedPod,
			},
			wantPods: []string{"sts-0"},
		},
		"JobSet Pods carry the UID of their child Job": {
			workload: makeDashboardWorkload("jobset-wl", "ns-1", "wl-uid-1", "jobset-uid-1"),
			pods: []corev1.Pod{
				{
					Name: "train-workers-0-0", Namespace: "ns-1",
					Labels:      map[string]string{"controller-uid": "child-job-uid-1"},
					Annotations: map[string]string{"kueue.x-k8s.io/workload": "jobset-wl"},
				},
				{
					Name: "train-workers-1-0", Namespace: "ns-1",
					Labels:      map[string]string{"controller-uid": "child-job-uid-3"},
					Annotations: map[string]string{"kueue.x-k8s.io/workload": "jobset-wl"},
				},
				{
					Name: "other-workers-0-0", Namespace: "ns-1",
					Labels:      map[string]string{"controller-uid": "child-job-uid-2"},
					Annotations: map[string]string{"kueue.x-k8s.io/workload": "other-wl"},
				},
			},
			wantPods: []string{"train-workers-0-0", "train-workers-1-0"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client := &fakeDashboardClient{
				workloads: []kueue.Workload{tc.workload},
				pods:      tc.pods,
			}
			h := &Handlers{client: client}

			got, _, err := h.fetchWorkloadsDashboardData(t.Context(), "ns-1", middleware.Identity{}, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			items := dashboardWorkloadItems(t, got)
			if len(items) != 1 {
				t.Fatalf("got %d workloads, want 1", len(items))
			}
			gotPods := make([]string, 0, len(items[0].Pods))
			for _, pod := range items[0].Pods {
				gotPods = append(gotPods, pod["name"].(string))
			}
			if diff := cmp.Diff(tc.wantPods, gotPods); diff != "" {
				t.Errorf("unexpected pods (-want,+got):\n%s", diff)
			}
		})
	}
}

func dashboardWorkloadItems(t *testing.T, got any) []workloadResult {
	t.Helper()

	workloadsResult, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", got)
	}
	items, ok := workloadsResult["items"].([]workloadResult)
	if !ok {
		t.Fatalf("expected []workloadResult, got %T", workloadsResult["items"])
	}
	return items
}

func makeDashboardWorkload(name, namespace, uid, jobUID string) kueue.Workload {
	return kueue.Workload{
		Name:      name,
		Namespace: namespace,
		UID:       types.UID(uid),
		Labels: map[string]string{
			"kueue.x-k8s.io/job-uid": jobUID,
		},
	}
}

func makeDashboardPod(name, namespace, controllerUID string) corev1.Pod {
	return corev1.Pod{
		Name:      name,
		Namespace: namespace,
		Labels: map[string]string{
			"controller-uid": controllerUID,
		},
	}
}

func TestFetchWorkloadsDashboardDataWorkloadsByUIDIncludesNamespace(t *testing.T) {
	client := &fakeDashboardClient{
		workloads: []kueue.Workload{
			makeDashboardWorkload("wl-1", "ns-1", "wl-uid-1", "job-uid-1"),
			makeDashboardWorkload("wl-1", "ns-2", "wl-uid-2", "job-uid-2"),
		},
	}
	h := &Handlers{client: client}

	got, _, err := h.fetchWorkloadsDashboardData(t.Context(), "", middleware.Identity{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The dashboard links each UID to /workload/<namespace>/<name>.
	want := map[types.UID]string{
		"wl-uid-1": "ns-1/wl-1",
		"wl-uid-2": "ns-2/wl-1",
	}
	if diff := cmp.Diff(want, got.(map[string]any)["workloads_by_uid"]); diff != "" {
		t.Errorf("unexpected workloads_by_uid (-want,+got):\n%s", diff)
	}
}
