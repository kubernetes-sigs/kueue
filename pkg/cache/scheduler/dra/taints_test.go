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

package dra

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/component-base/featuregate"
	draapi "k8s.io/dynamic-resource-allocation/api"
	resourceslicetracker "k8s.io/dynamic-resource-allocation/resourceslice/tracker"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
)

// The slices come from the client's cache, so a taint must land on a copy or it would
// persist into every later scheduling cycle.
func TestApplyRulesToSliceLeavesItsInputAlone(t *testing.T) {
	slice := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").
		Device("gpu-1").
		Obj()
	want := slice.DeepCopy()
	rules := []*resourceapi.DeviceTaintRule{{
		Name: "maintenance",
		Spec: resourceapi.DeviceTaintRuleSpec{
			DeviceSelector: &resourceapi.DeviceTaintSelector{},
			Taint: resourceapi.DeviceTaint{
				Key:    "example.com/maintenance",
				Effect: resourceapi.DeviceTaintEffectNoSchedule,
			},
		},
	}}

	patched := applyRulesToSlice(slice, rules)

	if diff := cmp.Diff(want, slice); diff != "" {
		t.Errorf("the input slice was modified (-want +got):\n%s", diff)
	}
	if len(patched.Spec.Devices[0].Taints) != 1 {
		t.Errorf("the returned slice carries %d taints, want 1", len(patched.Spec.Devices[0].Taints))
	}
}

// Pins applyRulesToSlice to resourceslice/tracker, so a vendor bump that changes the
// upstream rule fails here. Taint order is not compared: the tracker's is undefined.
func TestDeviceTaintsMatchUpstreamTracker(t *testing.T) {
	deviceSlices := []*resourceapi.ResourceSlice{
		testingdra.MakeResourceSlice("gpu-slice", "gpu.example.com").
			Pool("gpu-pool", 1, 1).Device("gpu-0").Device("gpu-1").Obj(),
		testingdra.MakeResourceSlice("other-slice", "other.example.com").
			Pool("other-pool", 1, 1).Device("acc-0").Obj(),
	}
	// A taint the driver already published, which the rules add to rather than replace.
	deviceSlices[0].Spec.Devices[1].Taints = []resourceapi.DeviceTaint{{
		Key:    "example.com/driver-owned",
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	}}

	cases := map[string][]*resourceapi.DeviceTaintRule{
		"no rules":            nil,
		"driver-wide":         {utiltesting.MakeDeviceTaintRule("r", "k").Driver("gpu.example.com").Obj()},
		"non-matching driver": {utiltesting.MakeDeviceTaintRule("r", "k").Driver("absent.example.com").Obj()},
		"pool-wide":           {utiltesting.MakeDeviceTaintRule("r", "k").Pool("gpu-pool").Obj()},
		"non-matching pool":   {utiltesting.MakeDeviceTaintRule("r", "k").Pool("absent-pool").Obj()},
		"one device":          {utiltesting.MakeDeviceTaintRule("r", "k").Driver("gpu.example.com").Device("gpu-0").Obj()},
		"device name only":    {utiltesting.MakeDeviceTaintRule("r", "k").Device("gpu-0").Obj()},
		"empty selector":      {utiltesting.MakeDeviceTaintRule("r", "k").Obj()},
		"absent selector":     {utiltesting.MakeDeviceTaintRule("r", "k").NoSelector().Obj()},
		"driver and pool disagree": {utiltesting.MakeDeviceTaintRule("r", "k").
			Driver("gpu.example.com").Pool("other-pool").Obj()},
		"two rules on one device": {
			utiltesting.MakeDeviceTaintRule("r1", "k1").Driver("gpu.example.com").Obj(),
			utiltesting.MakeDeviceTaintRule("r2", "k2").Device("gpu-0").Obj(),
		},
		"NoExecute": {utiltesting.MakeDeviceTaintRule("r", "k").
			Driver("gpu.example.com").Effect(resourceapi.DeviceTaintEffectNoExecute).Obj()},
	}

	for name, rules := range cases {
		t.Run(name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(deviceSlices)+len(rules))
			for _, slice := range deviceSlices {
				objects = append(objects, slice.DeepCopy())
			}
			for _, rule := range rules {
				objects = append(objects, rule.DeepCopy())
			}
			ctx := t.Context()
			clientset := k8sfake.NewClientset(objects...)
			sliceFactory := informers.NewSharedInformerFactory(clientset, 0)
			ruleFactory := informers.NewSharedInformerFactory(clientset, 0)
			tracker, err := resourceslicetracker.StartTracker(ctx, resourceslicetracker.Options{
				EnableDeviceTaintRules: true,
				SliceInformer:          draapi.NewInformerForResourceSlice(sliceFactory),
				TaintInformer:          ruleFactory.Resource().V1().DeviceTaintRules(),
			})
			if err != nil {
				t.Fatalf("starting the upstream tracker: %v", err)
			}
			t.Cleanup(tracker.Stop)

			sliceFactory.Start(ctx.Done())
			sliceFactory.WaitForCacheSync(ctx.Done())
			if err := wait.PollUntilContextTimeout(ctx, time.Millisecond, 10*time.Second, true,
				func(context.Context) (bool, error) {
					patched, err := tracker.ListPatchedResourceSlices()
					return err == nil && len(patched) == len(deviceSlices), nil
				}); err != nil {
				t.Fatalf("waiting for the upstream tracker to process the slices: %v", err)
			}

			ruleFactory.Start(ctx.Done())
			ruleFactory.WaitForCacheSync(ctx.Done())
			if err := wait.PollUntilContextTimeout(ctx, time.Millisecond, 10*time.Second, true,
				func(context.Context) (bool, error) { return tracker.HasSynced(), nil }); err != nil {
				t.Fatalf("waiting for the upstream tracker to sync: %v", err)
			}
			patched, err := tracker.ListPatchedResourceSlices()
			if err != nil {
				t.Fatalf("listing patched ResourceSlices: %v", err)
			}
			want := make([]*resourceapi.ResourceSlice, len(patched))
			for i, slice := range patched {
				want[i] = &resourceapi.ResourceSlice{}
				if err := draapi.Convert_api_ResourceSlice_To_v1_ResourceSlice(slice, want[i], nil); err != nil {
					t.Fatalf("converting patched ResourceSlice %q: %v", slice.Name, err)
				}
			}

			// The tracker keeps slices in the form of the DRA library, which sets unset
			// booleans to false on the way back, so Kueue's slices take the same way.
			got := make([]*resourceapi.ResourceSlice, len(deviceSlices))
			for i, slice := range deviceSlices {
				var converted draapi.ResourceSlice
				if err := draapi.Convert_v1_ResourceSlice_To_api_ResourceSlice(applyRulesToSlice(slice, rules), &converted, nil); err != nil {
					t.Fatalf("converting ResourceSlice %q: %v", slice.Name, err)
				}
				got[i] = &resourceapi.ResourceSlice{}
				if err := draapi.Convert_api_ResourceSlice_To_v1_ResourceSlice(&converted, got[i], nil); err != nil {
					t.Fatalf("converting ResourceSlice %q back: %v", slice.Name, err)
				}
			}

			if diff := cmp.Diff(want, got,
				cmpopts.IgnoreFields(resourceapi.ResourceSlice{}, "TypeMeta", "ObjectMeta"),
				cmpopts.SortSlices(func(a, b *resourceapi.ResourceSlice) bool { return a.Name < b.Name }),
				cmpopts.SortSlices(func(a, b resourceapi.DeviceTaint) bool { return a.Key < b.Key }),
				cmpopts.EquateEmpty(),
			); diff != "" {
				t.Errorf("slices differ from resourceslice/tracker (-tracker +kueue):\n%s", diff)
			}
		})
	}
}

// Rules are never listed where they would not be applied: Kubernetes 1.36 and older do not
// serve them as v1, where listing costs a discovery request every cycle, and with
// KueueDRAIntegrationDeviceTaints off Kueue ignores them.
func TestDeviceTaintRulesAreNotListed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := resourceapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	node := &corev1.Node{Name: "gpu-node"}
	deviceClass := &resourceapi.DeviceClass{Name: "gpu.example.com"}
	claimTemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "default").
		DeviceRequest("gpu", "gpu.example.com", 1).Obj()
	slice := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").Pool("gpu-pool", 1, 1).Device("gpu-0").Obj()

	cases := map[string]struct {
		served       bool
		featureGates map[featuregate.Feature]bool
	}{
		"the cluster does not serve the rules": {
			served:       false,
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationDeviceTaints: true},
		},
		"KueueDRAIntegrationDeviceTaints is off": {
			served:       true,
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationDeviceTaints: false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(node, deviceClass, claimTemplate, slice).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*resourceapi.DeviceTaintRuleList); ok {
							t.Error("DeviceTaintRules were listed although Kueue does not apply them")
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()

			checker := NewChecker(cl, &CELCache{}, tc.served, SnapshotState{}).WrapNodeFeasibilityEvaluator(&passthroughChecker{})
			requirements := &simulator.PodRequirements{
				PodTemplate: &corev1.PodTemplateSpec{
					Namespace: "default",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c", Image: "busybox"}},
						ResourceClaims: []corev1.PodResourceClaim{
							{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")},
						},
					},
				},
			}
			candidates := func(yield func(simulator.Candidate) bool) {
				yield(&testCandidate{node: node, id: "gpu-node"})
			}

			stats := &simulator.NodeExclusionStats{}
			feasible, err := checker.FindFeasibleNodes(t.Context(), candidates, requirements, stats)
			if err != nil {
				t.Fatalf("FindFeasibleNodes returned %v", err)
			}
			if len(feasible) != 1 {
				t.Errorf("got %d feasible nodes, want 1: the node has an untainted device", len(feasible))
			}
		})
	}
}
