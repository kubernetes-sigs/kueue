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

package tas

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestBelongsToNonTASCache(t *testing.T) {
	tests := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"nil pod": {
			pod:  nil,
			want: false,
		},
		"scheduled non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").Obj(),
			want: true,
		},
		"unscheduled pod": {
			pod:  testingpod.MakePod("pod", "ns").Obj(),
			want: false,
		},
		"scheduled TAS pod": {
			pod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Obj(),
			want: false,
		},
		"scheduled succeeded non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodSucceeded).Obj(),
			want: false,
		},
		"scheduled failed non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodFailed).Obj(),
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := belongsToNonTASCache(tc.pod); got != tc.want {
				t.Errorf("belongsToNonTASCache() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPodUsageReconcilerCreate(t *testing.T) {
	reconciler := &PodUsageReconciler{}

	tests := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"scheduled non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").Obj(),
			want: true,
		},
		"unscheduled pod": {
			pod:  testingpod.MakePod("pod", "ns").Obj(),
			want: false,
		},
		"scheduled TAS pod": {
			pod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Obj(),
			want: true,
		},
		"terminated scheduled non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodSucceeded).Obj(),
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := reconciler.Create(event.TypedCreateEvent[*corev1.Pod]{Object: tc.pod}); got != tc.want {
				t.Errorf("Create() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPodUsageReconcilerDelete(t *testing.T) {
	reconciler := &PodUsageReconciler{}

	tests := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"scheduled non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").Obj(),
			want: true,
		},
		"unscheduled pod": {
			pod:  testingpod.MakePod("pod", "ns").Obj(),
			want: false,
		},
		"scheduled TAS pod": {
			pod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Obj(),
			want: true,
		},
		"terminated scheduled non-TAS pod": {
			pod:  testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodSucceeded).Obj(),
			want: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := reconciler.Delete(event.TypedDeleteEvent[*corev1.Pod]{Object: tc.pod}); got != tc.want {
				t.Errorf("Delete() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPodUsageReconcilerUpdatePredicate(t *testing.T) {
	tests := map[string]struct {
		oldPod              *corev1.Pod
		newPod              *corev1.Pod
		want                bool
		wantWithoutResidual *bool
	}{
		"ignores status-only churn for scheduled non-TAS pod": {
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodPending).Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodRunning).Obj(),
			want:   false,
		},
		"reconciles when non-TAS pod gets scheduled": {
			oldPod: testingpod.MakePod("pod", "ns").StatusPhase(corev1.PodPending).Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodPending).Obj(),
			want:   true,
		},
		"reconciles when scheduled non-TAS pod terminates": {
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodRunning).Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodSucceeded).Obj(),
			want:   true,
		},
		"reconciles when scheduled non-TAS pod becomes TAS": {
			oldPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				StatusPhase(corev1.PodRunning).
				Obj(),
			newPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				StatusPhase(corev1.PodRunning).
				Obj(),
			want: true,
		},
		"reconciles when scheduled non-TAS pod becomes unscheduled": {
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodRunning).Obj(),
			newPod: testingpod.MakePod("pod", "ns").StatusPhase(corev1.PodRunning).Obj(),
			want:   true,
		},
		"reconciles when TAS pod becomes scheduled non-TAS": {
			oldPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				StatusPhase(corev1.PodRunning).
				Obj(),
			newPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				StatusPhase(corev1.PodRunning).
				Obj(),
			want: true,
		},
		"ignores TAS pod status-only churn": {
			oldPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				StatusPhase(corev1.PodPending).
				Obj(),
			newPod: testingpod.MakePod("pod", "ns").
				NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				StatusPhase(corev1.PodRunning).
				Obj(),
			want: false,
		},
		"reconciles when a TAS pod gains a Workload annotation": {
			wantWithoutResidual: new(false),
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Annotation(kueue.WorkloadAnnotation, "wl").Obj(),
			want: true,
		},
		"reconciles when a TAS pod changes slice annotation": {
			wantWithoutResidual: new(false),
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Annotation(kueue.WorkloadSliceNameAnnotation, "slice").Obj(),
			want: true,
		},
		"reconciles when a TAS pod gains a PodSet label": {
			wantWithoutResidual: new(false),
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				Label(constants.PodSetLabel, "worker").Obj(),
			want: true,
		},
		"reconciles when a TAS pod starts deleting without a spec update": {
			wantWithoutResidual: new(false),
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").Obj(),
			newPod: func() *corev1.Pod {
				pod := testingpod.MakePod("pod", "ns").NodeName("node-a").
					Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").Obj()
				now := metav1.Now()
				pod.DeletionTimestamp = &now
				return pod
			}(),
			want: true,
		},
		"reconciles when a TAS pod changes owners": {
			wantWithoutResidual: new(false),
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				OwnerReferenceWithUID("job", corev1.SchemeGroupVersion.WithKind("Pod"), "old").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
				OwnerReferenceWithUID("job", corev1.SchemeGroupVersion.WithKind("Pod"), "new").Obj(),
			want: true,
		},
		"ignores unscheduled non-TAS update": {
			oldPod: testingpod.MakePod("pod", "ns").StatusPhase(corev1.PodPending).Obj(),
			newPod: testingpod.MakePod("pod", "ns").StatusPhase(corev1.PodPending).Obj(),
			want:   false,
		},
		"reconciles when non-TAS pod resources change (resize)": {
			oldPod: func() *corev1.Pod {
				p := testingpod.MakePod("pod", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()
				p.Generation = 1
				return p
			}(),
			newPod: func() *corev1.Pod {
				p := testingpod.MakePod("pod", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "4").Obj()
				p.Generation = 2
				return p
			}(),
			want: true,
		},
		"reconciles when non-TAS pod moves between nodes": {
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-b").Request(corev1.ResourceCPU, "2").Obj(),
			want:   true,
		},
		"ignores non-TAS pod update with same resources": {
			oldPod: testingpod.MakePod("pod", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(),
			newPod: testingpod.MakePod("pod", "ns").NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj(),
			want:   false,
		},
		"ignores unscheduled non-TAS pod with changed resources": {
			oldPod: testingpod.MakePod("pod", "ns").Request(corev1.ResourceCPU, "2").Obj(),
			newPod: testingpod.MakePod("pod", "ns").Request(corev1.ResourceCPU, "4").Obj(),
			want:   false,
		},
	}

	reconciler := &PodUsageReconciler{}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for name, enabled := range map[string]bool{"residual accounting enabled": true, "residual accounting disabled": false} {
				t.Run(name, func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, enabled)
					want := tc.want
					if !enabled && tc.wantWithoutResidual != nil {
						want = *tc.wantWithoutResidual
					}
					got := reconciler.Update(event.TypedUpdateEvent[*corev1.Pod]{
						ObjectOld: tc.oldPod,
						ObjectNew: tc.newPod,
					})
					if got != want {
						t.Errorf("Update() = %v, want %v", got, want)
					}
				})
			}
		})
	}
}

func TestPodUsageReconcilerUpdate(t *testing.T) {
	reconciler := &PodUsageReconciler{}
	oldPod := testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodRunning).Obj()
	newPod := testingpod.MakePod("pod", "ns").NodeName("node-a").StatusPhase(corev1.PodSucceeded).Obj()

	got := reconciler.Update(event.TypedUpdateEvent[*corev1.Pod]{
		ObjectOld: oldPod,
		ObjectNew: newPod,
	})
	if !got {
		t.Errorf("Update() = %v, want %v", got, true)
	}
}

func TestDrainPendingNodes(t *testing.T) {
	tests := map[string]struct {
		initialNodes    []string
		objects         []corev1.Node
		interceptGet    bool
		wantPendingLen  int
		wantPendingKeys sets.Set[string]
	}{
		"empty set is a no-op": {
			wantPendingLen: 0,
		},
		"NotFound node is skipped without re-insert": {
			initialNodes:   []string{"deleted-node"},
			wantPendingLen: 0,
		},
		"existing node is drained": {
			initialNodes:   []string{"node-a"},
			objects:        []corev1.Node{{Name: "node-a"}},
			wantPendingLen: 0,
		},
		"duplicate nodes sharing a flavor are drained": {
			initialNodes: []string{"node-a", "node-a", "node-b"},
			objects: []corev1.Node{
				*testingnode.MakeNode("node-a").Label(corev1.LabelHostname, "node-a").Obj(),
				*testingnode.MakeNode("node-b").Label(corev1.LabelHostname, "node-b").Obj(),
			},
			wantPendingLen: 0,
		},
		"transient error re-inserts node for next cycle": {
			initialNodes:    []string{"flaky-node"},
			interceptGet:    true,
			wantPendingLen:  1,
			wantPendingKeys: sets.New[string]("flaky-node"),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder()
			for i := range tc.objects {
				builder = builder.WithObjects(&tc.objects[i])
			}
			if tc.interceptGet {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
						return errors.New("transient error")
					},
				})
			}
			cl := builder.Build()
			cache := schdcache.New(cl)
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("default").Levels(corev1.LabelHostname).Obj())
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("default").Obj())
			cq := utiltestingapi.MakeClusterQueue("cq").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "1").Obj()).Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			queues := qcache.NewManagerForUnitTests(cl, nil)
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			r := newPodUsageReconciler(cl, queues, cache, nil)

			for _, n := range tc.initialNodes {
				r.notifyFreedNode(n)
			}
			r.drainPendingNodes(ctx)

			if r.pending.nodes.Len() != tc.wantPendingLen {
				t.Errorf("pendingRequeueNodes has %d items, want %d", r.pending.nodes.Len(), tc.wantPendingLen)
			}
			if tc.wantPendingKeys != nil && !r.pending.nodes.Equal(tc.wantPendingKeys) {
				t.Errorf("pendingRequeueNodes = %v, want %v", r.pending.nodes, tc.wantPendingKeys)
			}
		})
	}
}

type fakeSimulatorFactory struct {
	pods *podtracker.Tracker
}

func (f *fakeSimulatorFactory) NewSimulator(_ context.Context, _ []*corev1.Node, pods *podtracker.Tracker, _ ...simulator.Option) (simulator.SchedulerSimulator, error) {
	// These tests only read capacity snapshots, without scheduling simulations.
	f.pods = pods
	return nil, nil
}

func TestPodUsageReconciler_Reconcile(t *testing.T) {
	podKey := types.NamespacedName{Namespace: "ns", Name: "pod"}
	tasPodKey := types.NamespacedName{Namespace: "ns", Name: "tas-pod"}
	errClientGet := errors.New("boom")

	oldNonTASPod := testingpod.MakePod("pod", "ns").UID("old-pod").
		NodeName("node-a").Request(corev1.ResourceCPU, "2").Obj()
	runningNonTASPod := testingpod.MakePod("pod", "ns").
		NodeName("node-a").
		StatusPhase(corev1.PodRunning).
		Request(corev1.ResourceCPU, "1").
		Obj()
	terminatedNonTASPod := runningNonTASPod.DeepCopy()
	terminatedNonTASPod.Status.Phase = corev1.PodSucceeded
	unscheduledPod := testingpod.MakePod("pod", "ns").Request(corev1.ResourceCPU, "1").Obj()

	runningTASPod := testingpod.MakePod("tas-pod", "ns").
		NodeName("node-a").
		Annotation(kueue.WorkloadAnnotation, "wl1").
		Annotation(kueue.PodSetRequiredTopologyAnnotation, "rack").
		StatusPhase(corev1.PodRunning).
		Request(corev1.ResourceCPU, "1").
		Obj()
	terminatedTASPod := runningTASPod.DeepCopy()
	terminatedTASPod.Status.Phase = corev1.PodSucceeded

	type testCase struct {
		podKey           types.NamespacedName
		featureGates     map[featuregate.Feature]bool
		preReconcileObj  *corev1.Pod
		objects          []client.Object
		seedNonTASPod    *corev1.Pod
		seedSimulator    bool
		seedTASUsage     bool
		setupTASCluster  bool
		getErr           error
		checkIdempotent  bool
		wantPendingNodes sets.Set[string]
	}

	tests := map[string]testCase{
		"deleted non-TAS pod frees node": {
			podKey:           podKey,
			seedNonTASPod:    runningNonTASPod,
			wantPendingNodes: sets.New("node-a"),
		},
		"terminated non-TAS pod frees node": {
			podKey:           podKey,
			objects:          []client.Object{terminatedNonTASPod},
			seedNonTASPod:    runningNonTASPod,
			wantPendingNodes: sets.New("node-a"),
		},
		"unscheduled pod does not notify freed node": {
			podKey:           podKey,
			objects:          []client.Object{unscheduledPod},
			wantPendingNodes: sets.New[string](),
		},
		"client Get error is returned": {
			podKey:           podKey,
			getErr:           errClientGet,
			wantPendingNodes: sets.New[string](),
		},
		"terminated TAS pod notifies freed node": {
			podKey:           tasPodKey,
			featureGates:     map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			objects:          []client.Object{terminatedTASPod},
			seedSimulator:    true,
			setupTASCluster:  true,
			checkIdempotent:  true,
			wantPendingNodes: sets.New("node-a"),
		},
		"deleted TAS pod notifies freed node": {
			podKey:           tasPodKey,
			featureGates:     map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			seedSimulator:    true,
			setupTASCluster:  true,
			checkIdempotent:  true,
			wantPendingNodes: sets.New("node-a"),
		},
		"terminated TAS pod clears simulator and physical usage": {
			podKey:           tasPodKey,
			featureGates:     map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			objects:          []client.Object{terminatedTASPod},
			seedSimulator:    true,
			seedTASUsage:     true,
			setupTASCluster:  true,
			checkIdempotent:  true,
			wantPendingNodes: sets.New("node-a"),
		},
		"deleted TAS pod clears simulator and physical usage": {
			podKey:           tasPodKey,
			featureGates:     map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			seedSimulator:    true,
			seedTASUsage:     true,
			setupTASCluster:  true,
			checkIdempotent:  true,
			wantPendingNodes: sets.New("node-a"),
		},
		"deleted TAS pod with only physical usage notifies freed node": {
			podKey:           tasPodKey,
			featureGates:     map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			seedTASUsage:     true,
			setupTASCluster:  true,
			checkIdempotent:  true,
			wantPendingNodes: sets.New("node-a"),
		},
	}

	recreatedCases := []struct {
		name     string
		requests corev1.ResourceList
		wantNode bool
	}{
		{name: "CPU request disappears", wantNode: true},
		{
			name:     "CPU disappears while memory increases",
			requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
			wantNode: true,
		},
		{
			name:     "CPU request decreases",
			requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			wantNode: true,
		},
		{
			name:     "CPU request stays unchanged",
			requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		},
		{
			name:     "CPU request increases",
			requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
		},
	}
	for _, rc := range recreatedCases {
		for mode, vectorized := range map[string]bool{"map requests": false, "vectorized requests": true} {
			newPod := testingpod.MakePod("pod", "ns").UID("new-pod").NodeName("node-a").Obj()
			newPod.Spec.Containers[0].Resources.Requests = rc.requests
			wantNodes := sets.New[string]()
			if rc.wantNode {
				wantNodes.Insert("node-a")
			}
			tests["recreated non-TAS pod ("+rc.name+", "+mode+")"] = testCase{
				podKey:           podKey,
				featureGates:     map[featuregate.Feature]bool{features.VectorizedResourceRequests: vectorized},
				preReconcileObj:  oldNonTASPod.DeepCopy(),
				objects:          []client.Object{newPod},
				checkIdempotent:  true,
				wantPendingNodes: wantNodes,
			}
		}
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)

			builder := utiltesting.NewClientBuilder()
			if tc.preReconcileObj != nil {
				builder = builder.WithObjects(tc.preReconcileObj)
			} else {
				builder = builder.WithObjects(tc.objects...)
			}
			if tc.getErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tc.getErr
					},
				})
			}
			cl := builder.Build()

			var simulatorFactory *fakeSimulatorFactory
			var cache *schdcache.Cache
			if tc.setupTASCluster {
				simulatorFactory = &fakeSimulatorFactory{}
				cache = schdcache.New(cl, schdcache.WithSimulatorFactory(simulatorFactory))
			} else {
				cache = schdcache.New(cl)
			}
			r := newPodUsageReconciler(cl, nil, cache, nil)

			var freeCapacity func() string
			var wantCapacity string
			if tc.setupTASCluster {
				cache.TASCache().SyncNode(testingnode.MakeNode("node-a").
					Label(corev1.LabelHostname, "node-a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj())
				cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("default").Levels(corev1.LabelHostname).Obj())
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("default").Obj())
				if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "2").Obj()).Obj()); err != nil {
					t.Fatal(err)
				}
				freeCapacity = func() string {
					t.Helper()
					snapshot, err := cache.Snapshot(ctx)
					if err != nil {
						t.Fatal(err)
					}
					capacity, err := snapshot.ClusterQueue("cq").TASFlavors["tas-flavor"].SerializeFreeCapacityPerDomain()
					if err != nil {
						t.Fatal(err)
					}
					return capacity
				}
				wantCapacity = freeCapacity()
			}

			if tc.preReconcileObj != nil {
				req := ctrl.Request{NamespacedName: tc.podKey}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				if r.pending.nodes.Len() != 0 {
					t.Fatalf("initial Pod unexpectedly freed capacity: %v", r.pending.nodes)
				}
				// Delete and create events can coalesce before reconciliation, so
				// the next Get observes the replacement without a NotFound result.
				if err := cl.Delete(ctx, tc.preReconcileObj); err != nil {
					t.Fatal(err)
				}
				for _, obj := range tc.objects {
					if err := cl.Create(ctx, obj); err != nil {
						t.Fatal(err)
					}
				}
			}

			if tc.seedNonTASPod != nil {
				cache.TASCache().UpdateNonTASUsage(tc.seedNonTASPod, log)
			}
			if tc.seedSimulator {
				cache.TrackPod(ctx, runningTASPod)
			}
			if tc.seedTASUsage {
				cache.TASCache().UpdateTASPodUsage(runningTASPod, log)
				if got := freeCapacity(); got == wantCapacity {
					t.Fatalf("seeding physical usage did not reduce free capacity: %s", got)
				}
			}

			req := ctrl.Request{NamespacedName: tc.podKey}
			_, err := r.Reconcile(ctx, req)
			if !errors.Is(err, tc.getErr) {
				t.Fatalf("Reconcile() error = %v, want %v", err, tc.getErr)
			}
			if !r.pending.nodes.Equal(tc.wantPendingNodes) {
				t.Errorf("pending nodes = %v, want %v", r.pending.nodes, tc.wantPendingNodes)
			}
			if tc.setupTASCluster {
				if pods := simulatorFactory.pods.Pods(); len(pods) != 0 {
					t.Errorf("simulator still tracks Pods: %v", pods)
				}
				if got := freeCapacity(); got != wantCapacity {
					t.Errorf("physical capacity = %s, want %s", got, wantCapacity)
				}
			}
			if tc.checkIdempotent {
				r.pending.drain()
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("repeated Reconcile() error = %v", err)
				}
				if r.pending.nodes.Len() != 0 {
					t.Errorf("repeated Reconcile notified freed nodes: %v", r.pending.nodes)
				}
			}
		})
	}
}
