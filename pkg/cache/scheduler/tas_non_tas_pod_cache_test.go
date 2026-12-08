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

package scheduler

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestNonTasUsageCacheRemovedNode(t *testing.T) {
	testCases := map[string]struct {
		setup    func(cache *nonTasUsageCache, log logr.Logger)
		action   func(cache *nonTasUsageCache, log logr.Logger) string
		wantNode string
	}{
		"update with succeeded pod returns node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				pod := testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()
				pod.Status.Phase = corev1.PodSucceeded
				return cache.update(pod, log)
			},
			wantNode: "node-a",
		},
		"update with failed pod returns node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				pod := testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()
				pod.Status.Phase = corev1.PodFailed
				return cache.update(pod, log)
			},
			wantNode: "node-a",
		},
		"update with terminated pod not in cache returns empty": {
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				pod := testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()
				pod.Status.Phase = corev1.PodSucceeded
				return cache.update(pod, log)
			},
		},
		"update with new running pod returns empty": {
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
		},
		"update existing running pod with decreased requests returns old node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "4").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			wantNode: "node-a",
		},
		"update existing running pod with increased requests returns empty": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "4").Obj(), log)
			},
		},
		"replacement pod without the old CPU request returns old node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				pod := testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").UID("old-pod").Obj()
				cache.update(pod, log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				pod := testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "0").UID("new-pod").Obj()
				delete(pod.Spec.Containers[0].Resources.Requests, corev1.ResourceCPU)
				return cache.update(pod, log)
			},
			wantNode: "node-a",
		},
		"update existing running pod moved to new node returns old node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-b").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			wantNode: "node-a",
		},
		"delete existing pod returns node": {
			setup: func(cache *nonTasUsageCache, log logr.Logger) {
				cache.update(testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(), log)
			},
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.delete(types.NamespacedName{Namespace: "ns", Name: "pod1"}, log)
			},
			wantNode: "node-a",
		},
		"delete non-existent pod returns empty": {
			action: func(cache *nonTasUsageCache, log logr.Logger) string {
				return cache.delete(types.NamespacedName{Namespace: "ns", Name: "ghost"}, log)
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			cache := &nonTasUsageCache{
				podUsage:  make(map[types.NamespacedName]podUsageValue),
				nodeUsage: make(map[string]resources.Requests),
			}
			if tc.setup != nil {
				tc.setup(cache, log)
			}
			got := tc.action(cache, log)
			if got != tc.wantNode {
				t.Errorf("got removedNode=%q, want %q", got, tc.wantNode)
			}
		})
	}
}

// verifyNodeUsageConsistency recomputes usage from podUsage (old O(pods) algorithm)
// and verifies it matches the incremental nodeUsage.
func verifyNodeUsageConsistency(t *testing.T, cache *nonTasUsageCache) {
	t.Helper()
	expected := make(map[string]resources.Requests)
	for _, pv := range cache.podUsage {
		if _, found := expected[pv.node]; !found {
			expected[pv.node] = resources.NewRequests()
		}
		expected[pv.node].Add(pv.usage)
		expected[pv.node].Add(resources.OnePodRequest)
	}
	got := collectNodeUsage(cache)
	if diff := cmp.Diff(expected, got, cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("nodeUsage inconsistent with podUsage (-recomputed +nodeUsage):\n%s", diff)
	}
}

func collectNodeUsage(cache *nonTasUsageCache) map[string]resources.Requests {
	usage := make(map[string]resources.Requests, len(cache.nodeUsage))
	cache.forEachNodeUsage(func(node string, reqs resources.Requests) {
		usage[node] = reqs.Clone()
	})
	return usage
}

func TestNonTasUsageCacheIncrementalUpdates(t *testing.T) {
	testCases := map[string]struct {
		initialPods []*corev1.Pod
		// podsUpdate, when set, mutates the initialPods in place after they
		// are first applied to the cache. Each mutated pod is then re-applied
		// via cache.update — exercising in-place transitions like a pod
		// moving between nodes or transitioning to PodSucceeded.
		podsUpdate func(pods []*corev1.Pod)
		// podsDelete is the set of pod keys to delete from the cache after
		// initialPods are applied (and after podsUpdate, if any).
		podsDelete    []client.ObjectKey
		wantNodeUsage map[string]resources.Requests
	}{
		"add then delete same pod": {
			initialPods: []*corev1.Pod{testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()},
			podsDelete:  []client.ObjectKey{{Namespace: "ns", Name: "pod1"}},
		},
		"multiple pods on same node": {
			initialPods: []*corev1.Pod{
				testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
				testingpod.MakePod("pod2", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(),
			},
			wantNodeUsage: map[string]resources.Requests{
				"node-a": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 3000, corev1.ResourcePods: 2}),
			},
		},
		"pod moves between nodes cleans up source node": {
			initialPods: []*corev1.Pod{testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "4").Obj()},
			podsUpdate: func(pods []*corev1.Pod) {
				pods[0].Spec.NodeName = "node-b"
			},
			wantNodeUsage: map[string]resources.Requests{
				"node-b": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 4000, corev1.ResourcePods: 1}),
			},
		},
		"pod resize on same node updates usage to new requests": {
			initialPods: []*corev1.Pod{testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj()},
			podsUpdate: func(pods []*corev1.Pod) {
				pods[0].Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("4")
			},
			wantNodeUsage: map[string]resources.Requests{
				"node-a": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 4000, corev1.ResourcePods: 1}),
			},
		},
		"resize one of two pods on same node updates only that pod's contribution": {
			initialPods: []*corev1.Pod{
				testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
				testingpod.MakePod("pod2", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(),
			},
			podsUpdate: func(pods []*corev1.Pod) {
				pods[0].Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("3")
			},
			wantNodeUsage: map[string]resources.Requests{
				"node-a": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 5000, corev1.ResourcePods: 2}),
			},
		},
		"terminated pod removes usage": {
			initialPods: []*corev1.Pod{testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()},
			podsUpdate: func(pods []*corev1.Pod) {
				pods[0].Status.Phase = corev1.PodSucceeded
			},
		},
		"delete non-existent key is no-op": {
			podsDelete: []client.ObjectKey{{Namespace: "ns", Name: "ghost"}},
		},
		"removing one of two pods leaves node entry": {
			initialPods: []*corev1.Pod{
				testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
				testingpod.MakePod("pod2", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
			},
			podsDelete: []client.ObjectKey{{Namespace: "ns", Name: "pod1"}},
			wantNodeUsage: map[string]resources.Requests{
				"node-a": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1}),
			},
		},
		"removing last pod cleans up node entry": {
			initialPods: []*corev1.Pod{
				testingpod.MakePod("pod1", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
				testingpod.MakePod("pod2", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "1").Obj(),
			},
			podsDelete: []client.ObjectKey{
				{Namespace: "ns", Name: "pod1"},
				{Namespace: "ns", Name: "pod2"},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			cache := &nonTasUsageCache{
				podUsage:  make(map[client.ObjectKey]podUsageValue),
				nodeUsage: make(map[string]resources.Requests),
			}

			for _, pod := range tc.initialPods {
				cache.update(pod, log)
			}
			if tc.podsUpdate != nil {
				tc.podsUpdate(tc.initialPods)
				for _, pod := range tc.initialPods {
					cache.update(pod, log)
				}
			}
			for _, key := range tc.podsDelete {
				cache.delete(key, log)
			}

			verifyNodeUsageConsistency(t, cache)

			wantUsage := tc.wantNodeUsage
			if wantUsage == nil {
				wantUsage = map[string]resources.Requests{}
			}
			if diff := cmp.Diff(wantUsage, collectNodeUsage(cache), cmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("collectNodeUsage() mismatch (-want +got):\n%s", diff)
			}

			// Explicitly verify the internal nodeUsage map has no leftover
			// entries — a missing delete() in removeNodeUsage would leave
			// zeroed Requests behind and leak memory as nodes turn over.
			if len(cache.nodeUsage) != len(wantUsage) {
				t.Errorf("len(cache.nodeUsage)=%d, want %d (zeroed entries must be removed to avoid memory leak)",
					len(cache.nodeUsage), len(wantUsage))
			}
			for node := range wantUsage {
				if _, found := cache.nodeUsage[node]; !found {
					t.Errorf("cache.nodeUsage missing expected entry for node %q", node)
				}
			}
		})
	}
}
