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
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

func makeTestNode(name string, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	node := testingnode.MakeNode(name).Taints(taints...)
	for k, v := range labels {
		node.Label(k, v)
	}
	return node.Obj()
}

func TestCELDeviceCheckNodeScope(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegrationPrioritizedList, true)

	mapper := NewResourceMapper()
	if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{
		{
			Name:             "res-1",
			DeviceClassNames: []corev1.ResourceName{"cls"},
		},
	}); err != nil {
		t.Fatalf("PopulateFromConfiguration failed: %v", err)
	}

	exactlyTemplate := func() *resourcev1.ResourceClaimTemplate {
		return utiltesting.MakeResourceClaimTemplate("claim", "ns1").
			DeviceRequest("gpu", "cls", 1).
			WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
			Obj()
	}

	firstAvailableTemplate := func() *resourcev1.ResourceClaimTemplate {
		return utiltesting.MakeResourceClaimTemplate("claim", "ns1").
			DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
				testingdra.MakeDeviceSubRequest("preferred", "cls", 1).
					CELSelector(`device.attributes["test-driver"].tier == "fast"`).
					Obj(),
				testingdra.MakeDeviceSubRequest("fallback", "cls", 1).
					CELSelector(`device.driver == "test-driver"`).
					Obj(),
			).Obj()).
			Obj()
	}

	sliceNodeA := func(name string) *resourcev1.ResourceSlice {
		return testingdra.MakeResourceSlice(name, "test-driver").
			Pool("node-a", 1, 1).
			NodeName("node-a").
			Device("dev-a").
			Attribute("test-driver/tier", "slow").
			Obj()
	}

	sliceNodeBNoTier := func(name string) *resourcev1.ResourceSlice {
		return testingdra.MakeResourceSlice(name, "test-driver").
			Pool("node-b", 1, 1).
			NodeName("node-b").
			Device("dev-b").
			Obj()
	}

	wantSingleGPU := map[kueue.PodSetReference]corev1.ResourceList{
		kueue.DefaultPodSetName: {"res-1": resource.MustParse("1")},
	}

	exactlyErrPath := field.NewPath("spec", "podSets").Index(0).
		Child("template", "spec", "resourceClaims").Index(0).
		Child("devices", "requests").Index(0).Child("exactly", "selectors")
	firstAvailableErrPath := field.NewPath("spec", "podSets").Index(0).
		Child("template", "spec", "resourceClaims").Index(0).
		Child("devices", "requests").Index(0).Child("firstAvailable").Index(0).Child("selectors")

	tests := map[string]struct {
		objects  []runtime.Object
		workload *kueue.Workload
		want     map[kueue.PodSetReference]corev1.ResourceList
		wantErr  field.ErrorList
	}{
		"exactly: nodeSelector excludes node with CEL error (error slice listed first)": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				makeTestNode("node-b", map[string]string{"pool": "b"}),
				// Name "a-slice-b" sorts before "z-slice-a" in fake client listing.
				sliceNodeBNoTier("a-slice-b"),
				sliceNodeA("z-slice-a"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "a"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"firstAvailable: nodeSelector excludes node with CEL error": {
			objects: []runtime.Object{
				firstAvailableTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				makeTestNode("node-b", map[string]string{"pool": "b"}),
				sliceNodeBNoTier("a-slice-b"),
				sliceNodeA("z-slice-a"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "a"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"exactly: required nodeAffinity excludes node with CEL error": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				makeTestNode("node-b", map[string]string{"pool": "b"}),
				sliceNodeBNoTier("a-slice-b"),
				sliceNodeA("z-slice-a"),
			},
			workload: func() *kueue.Workload {
				ps := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()
				ps.Template.Spec.Affinity = &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{
								MatchExpressions: []corev1.NodeSelectorRequirement{{
									Key:      "pool",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"a"},
								}},
							}},
						},
					},
				}
				return utiltestingapi.MakeWorkload("wl", "ns1").PodSets(*ps).Obj()
			}(),
			want: wantSingleGPU,
		},
		"exactly: untolerated taint does not exclude node, so its CEL error is preserved": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil, corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}),
				sliceNodeBNoTier("a-slice-b"),
				sliceNodeA("z-slice-a"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(exactlyErrPath, nil, ""),
			},
		},
		"exactly: tolerated taint keeps node allowed and preserves CEL error": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil, corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}),
				sliceNodeA("a-slice-a"),
				sliceNodeBNoTier("z-slice-b"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Toleration(corev1.Toleration{
						Key:      "dedicated",
						Operator: corev1.TolerationOpEqual,
						Value:    "other",
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(exactlyErrPath, nil, ""),
			},
		},
		"exactly: both nodes allowed preserves CEL error regardless of listing order": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil),
				sliceNodeA("a-slice-a"),
				sliceNodeBNoTier("z-slice-b"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(exactlyErrPath, nil, ""),
			},
		},
		"firstAvailable: both nodes allowed preserves CEL error": {
			objects: []runtime.Object{
				firstAvailableTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil),
				sliceNodeA("a-slice-a"),
				sliceNodeBNoTier("z-slice-b"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstAvailableErrPath, nil, ""),
			},
		},
		"exactly: podSpec.NodeName excludes other node with CEL error": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil),
				sliceNodeBNoTier("a-slice-b"),
				sliceNodeA("z-slice-a"),
			},
			workload: func() *kueue.Workload {
				ps := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()
				ps.Template.Spec.NodeName = "node-a"
				return utiltestingapi.MakeWorkload("wl", "ns1").PodSets(*ps).Obj()
			}(),
			want: wantSingleGPU,
		},
		"exactly: devices split across two allowed nodes do not satisfy single-pod count": {
			objects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "cls", 2).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil),
				sliceNodeA("slice-a"),
				testingdra.MakeResourceSlice("slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(exactlyErrPath, errors.New("")),
			},
		},
		"exactly: AllNodes slice satisfies allowed node": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				makeTestNode("node-b", map[string]string{"pool": "b"}),
				sliceNodeBNoTier("a-slice-b"),
				testingdra.MakeResourceSlice("z-slice-all", "test-driver").
					Pool("shared", 1, 1).
					AllNodes().
					Device("dev-shared").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "a"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"exactly: ResourceSlice NodeSelector filters devices per node": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"zone": "us-west"}),
				makeTestNode("node-b", map[string]string{"zone": "us-east"}),
				func() *resourcev1.ResourceSlice {
					s := testingdra.MakeResourceSlice("a-slice-east", "test-driver").
						Pool("east", 1, 1).
						Device("dev-east").
						Obj()
					s.Spec.NodeName = nil
					s.Spec.NodeSelector = &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "zone",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"us-east"},
							}},
						}},
					}
					return s
				}(),
				func() *resourcev1.ResourceSlice {
					s := testingdra.MakeResourceSlice("z-slice-west", "test-driver").
						Pool("west", 1, 1).
						Device("dev-west").
						Attribute("test-driver/tier", "slow").
						Obj()
					s.Spec.NodeName = nil
					s.Spec.NodeSelector = &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "zone",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"us-west"},
							}},
						}},
					}
					return s
				}(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"zone": "us-west"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"exactly: PerDeviceNodeSelection evaluates every device of a slice that reaches the node": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				makeTestNode("node-b", map[string]string{"pool": "b"}),
				func() *resourcev1.ResourceSlice {
					s := testingdra.MakeResourceSlice("per-device-slice", "test-driver").
						Pool("shared-pool", 1, 1).
						Device("dev-b").
						Device("dev-a").
						Attribute("test-driver/tier", "slow").
						Obj()
					s.Spec.NodeName = nil
					s.Spec.PerDeviceNodeSelection = new(true)
					s.Spec.Devices[0].NodeName = new("node-b")
					s.Spec.Devices[1].NodeName = new("node-a")
					return s
				}(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "a"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(exactlyErrPath, nil, ""),
			},
		},
		"exactly: succeeds when one allowed node fits and another allowed node simply does not match": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil),
				testingdra.MakeResourceSlice("a-slice-fast", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Attribute("test-driver/tier", "fast").
					Obj(),
				sliceNodeA("z-slice-a"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"exactly: matching device only on a NoSchedule-tainted node is not a shortage": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil, corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}),
				testingdra.MakeResourceSlice("a-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "fast").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"firstAvailable: matching device only on a NoSchedule-tainted node is not a shortage": {
			objects: []runtime.Object{
				firstAvailableTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", nil),
				makeTestNode("node-b", nil, corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}),
				testingdra.MakeResourceSlice("z-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"exactly: no allowed nodes returns shortage error": {
			objects: []runtime.Object{
				exactlyTemplate(),
				testingdra.MakeDeviceClass("cls").Obj(),
				makeTestNode("node-a", map[string]string{"pool": "a"}),
				sliceNodeA("slice-a"),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "nonexistent"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(exactlyErrPath, errors.New("")),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithRuntimeObjects(tc.objects...).
				WithIndex(&resourcev1.ResourceSlice{}, "spec.driver", func(obj client.Object) []string {
					return []string{obj.(*resourcev1.ResourceSlice).Spec.Driver}
				}).
				Build()

			got, errs := GetResourceRequestsForResourceClaimTemplates(ctx, cl, NewResourceSliceCache(cl), mapper, tc.workload, false)

			if diff := cmp.Diff(tc.wantErr, errs, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("unexpected errors (-want +got):\n%s\ngot errors: %v", diff, errs)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("unexpected resources (-want +got):\n%s", diff)
			}
		})
	}
}
