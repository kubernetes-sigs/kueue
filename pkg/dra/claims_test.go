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
	"math"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

func Test_GetResourceRequests(t *testing.T) {
	tmpl := utiltesting.MakeResourceClaimTemplate("claim-tmpl-1", "ns1").
		DeviceRequest("device-request", "test-deviceclass-1", 2).
		Obj()

	celPoolError := field.ErrorList{field.InternalError(
		field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
		errors.New(""),
	)}
	celPoolResources := map[kueue.PodSetReference]corev1.ResourceList{
		"main": {"res-1": resource.MustParse("2")},
	}

	claim := utiltesting.MakeResourceClaim("claim-2", "ns1").
		DeviceRequest("device-request", "test-deviceclass-2", 1).
		Obj()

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
		workload     *kueue.Workload
		extraObjects []runtime.Object
		// mappings replaces the default res-1/res-2 mappings when set.
		mappings        []configapi.DeviceClassMapping
		featureGates    map[featuregate.Feature]bool
		skipDeviceCheck bool
		// excluded lists the DeviceClasses from resources.excludeDeviceClassNames.
		excluded []corev1.ResourceName
		want     map[kueue.PodSetReference]corev1.ResourceList
		wantErr  field.ErrorList
	}{
		"An Exactly request on a logical resource named cpu is charged in whole units": {
			extraObjects: []runtime.Object{testingdra.MakeDeviceClass("test-deviceclass-1").Obj()},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					Obj()).
				Obj(),
			mappings: []configapi.DeviceClassMapping{{Name: corev1.ResourceCPU, DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1"}}},
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {corev1.ResourceCPU: resource.MustParse("2")},
			},
		},
		"A prioritized list on a logical resource named cpu is charged in whole units like an Exactly request": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-fa").
					Obj()).
				Obj(),
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r", testingdra.MakeDeviceSubRequest("fast", "test-deviceclass-1", 2).Obj()).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			mappings: []configapi.DeviceClassMapping{{Name: corev1.ResourceCPU, DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1"}}},
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {corev1.ResourceCPU: resource.MustParse("2")},
			},
		},
		"Single claim template with single device": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaim("req-2", "claim-2").
					Obj()).
				Obj(),
			extraObjects: []runtime.Object{testingdra.MakeDeviceClass("test-deviceclass-1").Obj()},
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {
					"res-1": resource.MustParse("2"),
				},
			},
		},
		"Unmapped DeviceClass returns error": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaim("req-2", "claim-2").
					Obj()).
				Obj(),
			extraObjects: []runtime.Object{testingdra.MakeDeviceClass("test-deviceclass-1").Obj()},
			mappings:     []configapi.DeviceClassMapping{},
			wantErr: field.ErrorList{
				field.NotFound(field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("resourceClaimTemplateName"), ""),
			},
		},
		"Two containers each using different claim templates": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-a", "claim-tmpl-1").
					ResourceClaimTemplate("req-b", "claim-tmpl-2").
					Containers(
						corev1.Container{
							Name:  "c1",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "req-a"}},
							},
						},
						corev1.Container{
							Name:  "c2",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "req-b"}},
							},
						},
					).
					Obj()).
				Obj(),
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-2", "ns1").
					DeviceRequest("device-request", "test-deviceclass-2", 1).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-2").Obj(),
			},
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2"), "res-2": resource.MustParse("1")}},
		},
		"Two containers sharing one claim template": {
			extraObjects: []runtime.Object{testingdra.MakeDeviceClass("test-deviceclass-1").Obj()},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-a", "claim-tmpl-1").
					Containers(
						corev1.Container{
							Name:  "c1",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "req-a"}},
							},
						},
						corev1.Container{
							Name:  "c2",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "req-a"}},
							},
						},
					).
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"Single template requesting two devices": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-3", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-x", "claim-tmpl-3").
					Containers(
						corev1.Container{
							Name:  "c",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "req-x"}},
							},
						},
					).
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"Init and regular container sharing one template": {
			extraObjects: []runtime.Object{testingdra.MakeDeviceClass("test-deviceclass-1").Obj()},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("rc", "claim-tmpl-1").
					InitContainers(
						corev1.Container{
							Name:  "init",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "rc"}},
							},
						},
					).
					Containers(
						corev1.Container{
							Name:  "main",
							Image: "pause",
							Resources: corev1.ResourceRequirements{
								Claims: []corev1.ResourceClaim{{Name: "rc"}},
							},
						},
					).
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"AllocationMode All returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-all", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 0).
					AllocationModeAll().
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-all", "claim-tmpl-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "allocationMode"),
					"",
					"",
				),
			},
		},
		"CEL selectors with DeviceClassName counts correctly": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel", "claim-tmpl-cel").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {
					"res-1": resource.MustParse("1"),
				},
			},
		},
		"CEL pool validation excludes stale devices from a complete newer generation": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("a-old", "test-driver").
					Pool("pool-1", 1, 1).
					Device("old-0").
					Obj(),
				testingdra.MakeResourceSlice("z-new", "test-driver").
					Pool("pool-1", 2, 1).
					Device("new-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation excludes stale slices listed after the latest generation": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("a-new", "test-driver").
					Pool("pool-1", 2, 1).
					Device("new-0").
					Obj(),
				testingdra.MakeResourceSlice("z-old", "test-driver").
					Pool("pool-1", 1, 1).
					Device("old-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation excludes an incomplete latest generation and does not fall back": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("a-old", "test-driver").
					Pool("pool-1", 1, 1).
					Device("old-0").
					Device("old-1").
					Obj(),
				testingdra.MakeResourceSlice("z-new", "test-driver").
					Pool("pool-1", 2, 2).
					Device("new-0").
					Device("new-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation excludes an incomplete pool without older slices": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation accepts all slices of the complete latest generation": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("a-old", "test-driver").
					Pool("pool-1", 1, 1).
					Device("old-0").
					Obj(),
				testingdra.MakeResourceSlice("b-new", "test-driver").
					Pool("pool-1", 2, 2).
					Device("new-0").
					Obj(),
				testingdra.MakeResourceSlice("c-new", "test-driver").
					Pool("pool-1", 2, 2).
					Device("new-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation keeps complete pools when another pool is incomplete": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Device("dev-1").
					Obj(),
				testingdra.MakeResourceSlice("slice-2", "test-driver").
					Pool("pool-2", 2, 2).
					Device("other-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation treats identically named pools from different drivers independently": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
				testingdra.MakeResourceSlice("slice-2", "other-driver").
					Pool("pool-1", 2, 1).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation preserves device order for overlapping requests across pools": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-overlap", "ns1").
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors("true").
					DeviceRequest("selected", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].selected == "true"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("a-unselected", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/selected", "false").
					Obj(),
				testingdra.MakeResourceSlice("z-selected", "test-driver").
					Pool("pool-2", 1, 1).
					Device("dev-1").
					Attribute("test-driver/selected", "true").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-overlap", "claim-tmpl-cel-overlap").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation includes slices without devices in the completeness check": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Device("dev-1").
					Obj(),
				testingdra.MakeResourceSlice("slice-2", "test-driver").
					Pool("pool-1", 1, 2).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation excludes incomplete pools with a counter source": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			mappings: []configapi.DeviceClassMapping{{
				Name:             "res-1",
				DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1"},
				Sources: []configapi.DeviceClassSourceConfig{{
					Counter: &configapi.DeviceClassCounterSource{
						Name:           "memory",
						Driver:         "test-driver",
						DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
					},
				}},
			}},
			wantErr: celPoolError,
		},
		"CEL pool validation excludes incomplete pools with a capacity source": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			mappings: []configapi.DeviceClassMapping{{
				Name:             "res-1",
				DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1"},
				Sources: []configapi.DeviceClassSourceConfig{{
					Capacity: &configapi.DeviceClassCapacitySource{
						Name:           "test-driver/memory",
						Driver:         "test-driver",
						DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
					},
				}},
			}},
			wantErr: celPoolError,
		},
		"CEL pool validation excludes a pool with duplicate device names": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Obj(),
				testingdra.MakeResourceSlice("slice-2", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation excludes a pool whose devices consume an unknown counter set": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					CounterConsumption("gpu-0", "memory", "10Gi").
					Device("dev-1").
					CounterConsumption("gpu-0", "memory", "10Gi").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL pool validation accepts a pool whose devices consume a published counter set": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("counters", "test-driver").
					Pool("pool-1", 1, 2).
					CounterSet("gpu-0", "memory", "40Gi").
					Obj(),
				testingdra.MakeResourceSlice("devices", "test-driver").
					Pool("pool-1", 1, 2).
					Device("dev-0").
					CounterConsumption("gpu-0", "memory", "10Gi").
					Device("dev-1").
					CounterConsumption("gpu-0", "memory", "10Gi").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation keeps valid pools when another pool is invalid": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dup-0").
					Device("dup-0").
					Obj(),
				testingdra.MakeResourceSlice("slice-2", "test-driver").
					Pool("pool-2", 1, 1).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			want: celPoolResources,
		},
		"CEL pool validation excludes invalid pools with a counter source": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-pool", "ns1").
					DeviceRequest("device-request", "test-deviceclass-1", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-cel-pool", "claim-tmpl-cel-pool").
					Obj()).
				Obj(),
			mappings: []configapi.DeviceClassMapping{{
				Name:             "res-1",
				DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1"},
				Sources: []configapi.DeviceClassSourceConfig{{
					Counter: &configapi.DeviceClassCounterSource{
						Name:           "memory",
						Driver:         "test-driver",
						DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
					},
				}},
			}},
			wantErr: celPoolError,
		},
		"CEL selectors pre-filtered by DeviceClass selectors": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-filtered", "ns1").
					DeviceRequest("req", "gpu-class", 1).
					WithCELSelectors(`device.driver == "gpu-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("gpu-class").
					CELSelector(`device.driver == "gpu-driver"`).
					Obj(),
				testingdra.MakeResourceSlice("gpu-slice", "gpu-driver").
					Pool("gpu-pool", 1, 1).
					Device("gpu-0").
					Obj(),
				testingdra.MakeResourceSlice("nic-slice", "nic-driver").
					Pool("nic-pool", 1, 1).
					Device("nic-0").
					Device("nic-1").
					Device("nic-2").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-filtered", "claim-tmpl-cel-filtered").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {
					"res-1": resource.MustParse("1"),
				},
			},
		},
		"DeviceClass selectors exclude devices matching the request selector": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-cel-filtered", "ns1").
					DeviceRequest("req", "gpu-class", 2).
					WithCELSelectors("true").
					Obj(),
				testingdra.MakeDeviceClass("gpu-class").
					CELSelector(`device.driver == "gpu-driver"`).
					Obj(),
				testingdra.MakeResourceSlice("gpu-slice", "gpu-driver").
					Pool("gpu-pool", 1, 1).
					Device("gpu-0").
					Obj(),
				testingdra.MakeResourceSlice("nic-slice", "nic-driver").
					Pool("nic-pool", 1, 1).
					Device("nic-0").
					Device("nic-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-filtered", "claim-tmpl-cel-filtered").
					Obj()).
				Obj(),
			wantErr: celPoolError,
		},
		"CEL selectors with unsatisfiable expression returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-unsat", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 2).
					WithCELSelectors(`device.driver == "nonexistent-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-2", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-unsat", "claim-tmpl-unsat").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"CEL selector on allowMultipleAllocations matches a device that allows multiple allocations": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-shared", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithCELSelectors("device.allowMultipleAllocations == true").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-shared", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").AllowMultipleAllocations(true).
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-shared", "claim-tmpl-shared").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {
					"res-1": resource.MustParse("1"),
				},
			},
		},
		"CEL selector on allowMultipleAllocations does not match a device that allows multiple allocations when negated": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-exclusive", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 2).
					WithCELSelectors("!device.allowMultipleAllocations").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-exclusive", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").AllowMultipleAllocations(true).
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-exclusive", "claim-tmpl-exclusive").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"CEL selectors with insufficient matching devices returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-insuf", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 3).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-3", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-insuf", "claim-tmpl-insuf").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"CEL selectors on a firstAvailable request fall back to the next alternative with enough devices": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-fallback", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r",
						testingdra.MakeDeviceSubRequest("big", "test-deviceclass-1", 2).CELSelector(`device.attributes["test-driver"].big == "true"`).Obj(),
						testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 2).CELSelector("true").Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-fallback", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/big", "true").
					Device("dev-1").
					Attribute("test-driver/big", "false").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-fallback", "claim-tmpl-fa-fallback").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"CEL selectors on a firstAvailable request with no alternative matching enough devices returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-short", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r",
						testingdra.MakeDeviceSubRequest("big", "test-deviceclass-1", 3).CELSelector(`device.attributes["test-driver"].big == "true"`).Obj(),
						testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 3).CELSelector("true").Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-short", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/big", "true").
					Device("dev-1").
					Attribute("test-driver/big", "false").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-short", "claim-tmpl-fa-short").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("firstAvailable"),
					errors.New(""),
				),
			},
		},
		"CEL selectors on a firstAvailable request are not checked when an alternative has no CEL selector": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-nocel", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r",
						testingdra.MakeDeviceSubRequest("big", "test-deviceclass-1", 3).CELSelector(`device.attributes["test-driver"].big == "true"`).Obj(),
						testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 3).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-nocel", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/big", "true").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-nocel", "claim-tmpl-fa-nocel").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"CEL selectors on a firstAvailable alternative that falls short leave its devices to later requests": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-release", "ns1").
					DeviceRequests(
						testingdra.MakeFirstAvailableRequest("r0",
							testingdra.MakeDeviceSubRequest("big", "test-deviceclass-1", 2).CELSelector(`device.attributes["test-driver"].big == "true"`).Obj(),
							testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 2).CELSelector("true").Obj(),
						).Obj(),
						testingdra.MakeDeviceRequest("r1", "test-deviceclass-1", 1).CELSelector("true").Obj(),
					).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-release", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/big", "true").
					Device("dev-1").
					Attribute("test-driver/big", "false").
					Device("dev-2").
					Attribute("test-driver/big", "false").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-release", "claim-tmpl-fa-release").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"CEL selectors on a firstAvailable request reserve the devices of the alternative that matches": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-reserve", "ns1").
					DeviceRequests(
						testingdra.MakeFirstAvailableRequest("r0",
							testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 2).CELSelector("true").Obj(),
						).Obj(),
						testingdra.MakeDeviceRequest("r1", "test-deviceclass-1", 1).CELSelector("true").Obj(),
					).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-reserve", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Device("dev-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-reserve", "claim-tmpl-fa-reserve").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors do not double-count devices": {
			extraObjects: []runtime.Object{
				// Two requests each wanting 1 device, but only 1 device exists.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-multi", "ns1").
					DeviceRequest("req-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					DeviceRequest("req-b", "test-deviceclass-1", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-multi", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-multi", "claim-tmpl-multi").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors move an earlier request to a device that a later request does not need": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"Multi-request CEL selectors fall back to the next firstAvailable alternative when a later request needs the device of the first": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequests(
						testingdra.MakeFirstAvailableRequest("first-a-then-b",
							testingdra.MakeDeviceSubRequest("a", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].id == "a"`).Obj(),
							testingdra.MakeDeviceSubRequest("b", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].id == "b"`).Obj(),
						).Obj(),
						testingdra.MakeDeviceRequest("only-a", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].id == "a"`).Obj(),
					).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"Multi-request CEL selectors keep the first firstAvailable alternative when another device lets it satisfy the claim": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequests(
						testingdra.MakeFirstAvailableRequest("any-then-probe",
							testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 1).CELSelector(`true`).Obj(),
							testingdra.MakeDeviceSubRequest("probe", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].missing == "yes"`).Obj(),
						).Obj(),
						testingdra.MakeDeviceRequest("only-a", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].id == "a"`).Obj(),
					).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"Multi-request CEL selectors choose another pair of devices for a request with count 2": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("any-two", "test-deviceclass-1", 2).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"Multi-request CEL selectors are not evaluated for later requests until the earlier ones fit": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("not-c", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id != "c"`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					DeviceRequest("value", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].value == "yes"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Attribute("test-driver/value", "yes").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"Multi-request CEL selectors do not return an evaluation error on a device that the search does not reach": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("fails-on-c", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "c" ? device.attributes["test-driver"].missing == "yes" : true`).
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"Multi-request CEL selectors return the evaluation error of the first device tried": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("fails-on-c", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "c" ? device.attributes["test-driver"].missing == "yes" : true`).
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					nil, "",
				),
			},
		},
		"Multi-request CEL selectors keep the shortage with an evaluation error reached while trying other devices": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("b-fails-on-c", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "c" ? device.attributes["test-driver"].missing == "yes" : device.attributes["test-driver"].id == "b"`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(2).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors return the evaluation error of a device that an earlier request gives back, even when the later request cannot fit": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("not-c", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id != "c"`).
					DeviceRequest("two-fails-on-a", "test-deviceclass-1", 2).
					WithCELSelectors(`device.attributes["test-driver"].value == "yes"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Attribute("test-driver/value", "yes").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Attribute("test-driver/value", "no").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors are not evaluated on a device that an earlier request uses": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("any-two", "test-deviceclass-1", 2).
					WithCELSelectors(`true`).
					DeviceRequest("value", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].value == "yes"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Attribute("test-driver/value", "yes").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Attribute("test-driver/value", "no").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"Multi-request CEL selectors return the evaluation errors and the shortage of the first request that falls short": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("fails", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].missing == "yes"`).
					DeviceRequest("only-x", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "x"`).
					DeviceRequest("only-y", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "y"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors report the shortage of a request that needs a device matched before an evaluation error": {
			extraObjects: []runtime.Object{
				// two-yes matches dev-a and then fails on dev-b, so only-a cannot take dev-a.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("two-yes", "test-deviceclass-1", 2).
					WithCELSelectors(`device.attributes["test-driver"].value == "yes"`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Attribute("test-driver/value", "yes").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors return the evaluation error of a request after the one that falls short": {
			extraObjects: []runtime.Object{
				// fails-on-x reaches dev-x only after the search moves two-any to dev-z and dev-w.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("two-any", "test-deviceclass-1", 2).
					WithCELSelectors(`true`).
					DeviceRequest("only-y", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "y"`).
					DeviceRequest("fails-on-x", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "x" ? device.attributes["test-driver"].missing == "yes" : false`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-x").
					Attribute("test-driver/id", "x").
					Device("dev-y").
					Attribute("test-driver/id", "y").
					Device("dev-z").
					Attribute("test-driver/id", "z").
					Device("dev-w").
					Attribute("test-driver/id", "w").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(2).Child("exactly", "selectors"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors return the DeviceClass error of a request that only the search reaches": {
			extraObjects: []runtime.Object{
				// The first pass stops at only-a, so the search is the first to compile the
				// selector of test-deviceclass-2.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("any", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					DeviceRequest("bad-class", "test-deviceclass-2", 1).
					WithCELSelectors(`true`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-2").CELSelector("this is not valid CEL!!!").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(2).Index(0).Child("cel", "expression"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors report the shortage without spending the search on a firstAvailable alternative that matches too few devices": {
			extraObjects: []runtime.Object{
				// "main" matches 17 of the 18 devices it needs, and "spare" has 18 only with
				// dev-first, which only-first needs. A search that still counted the devices
				// known not to match "main" would run out of steps and let the claim through.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequests(
						testingdra.MakeFirstAvailableRequest("main-then-spare",
							testingdra.MakeDeviceSubRequest("main", "test-deviceclass-1", 18).CELSelector(`device.attributes["test-driver"].group in ["first", "main"]`).Obj(),
							testingdra.MakeDeviceSubRequest("spare", "test-deviceclass-1", 18).CELSelector(`device.attributes["test-driver"].group != "other"`).Obj(),
						).Obj(),
						testingdra.MakeDeviceRequest("only-first", "test-deviceclass-1", 1).CELSelector(`device.attributes["test-driver"].group == "first"`).Obj(),
					).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-first").
					Attribute("test-driver/group", "first").
					Devices("dev-main", 16, "test-driver/group", "main").
					Devices("dev-spare", 1, "test-driver/group", "spare").
					Devices("dev-other", 6, "test-driver/group", "other").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors find devices among 40,000 and reach the next request before the search runs out of steps": {
			extraObjects: []runtime.Object{
				// Counting all 40,000 devices for each device that the search picks would
				// run out of steps before j-or-k tries dev-k, and let the claim through.
				// Only a search past only-j compiles the selector of test-deviceclass-2.
				// The fake client takes more devices in one ResourceSlice than the API
				// allows; the check joins all ResourceSlices into one list anyway.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("many", "test-deviceclass-1", 28).
					WithCELSelectors(`device.attributes["test-driver"].id == "many"`).
					DeviceRequest("j-or-k", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id in ["j", "k"]`).
					DeviceRequest("only-j", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "j"`).
					DeviceRequest("bad-class", "test-deviceclass-2", 1).
					WithCELSelectors(`true`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-2").CELSelector("this is not valid CEL!!!").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Devices("dev-many", 28, "test-driver/id", "many").
					Device("dev-j").
					Attribute("test-driver/id", "j").
					Device("dev-k").
					Attribute("test-driver/id", "k").
					Devices("dev-other", 39970, "test-driver/id", "other").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(3).Index(0).Child("cel", "expression"),
					nil, "",
				),
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(2).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"Multi-request CEL selectors let the claim through when the search runs out of steps before it finds devices": {
			extraObjects: []runtime.Object{
				// r-0 can take dev-10, but the search runs out of steps before it tries dev-10 for r-0.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-backtrack", "ns1").
					DeviceRequest("r-0", "test-deviceclass-1", 1).
					WithCELSelectors(`true`).
					DeviceRequest("r-1", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-2", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-3", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-4", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-5", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-6", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-7", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-8", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-9", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					DeviceRequest("r-10", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-backtrack", "test-driver").
					Pool("pool-1", 1, 1).
					Devices("dev", 10, "test-driver/eligible", "yes").
					Device("dev-10").
					Attribute("test-driver/eligible", "no").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-backtrack", "claim-tmpl-backtrack").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("11")},
			},
		},
		"Invalid CEL selector returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-badcel", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithCELSelectors("this is not valid CEL!!!").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-badcel", "claim-tmpl-badcel").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					"",
					"",
				),
			},
		},
		"CEL selectors with unsatisfiable expression succeeds when skipDeviceCheck is true": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-unsat-skip", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 2).
					WithCELSelectors(`device.driver == "nonexistent-driver"`).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-unsat-skip", "claim-tmpl-unsat-skip").
					Obj()).
				Obj(),
			skipDeviceCheck: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"Invalid CEL selector still returns error when skipDeviceCheck is true": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-badcel-skip", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithCELSelectors("this is not valid CEL!!!").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-badcel-skip", "claim-tmpl-badcel-skip").
					Obj()).
				Obj(),
			skipDeviceCheck: true,
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					"",
					"",
				),
			},
		},
		"CEL selectors on a firstAvailable request with no alternative matching enough devices succeeds when skipDeviceCheck is true": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-short-skip", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r",
						testingdra.MakeDeviceSubRequest("big", "test-deviceclass-1", 3).CELSelector(`device.attributes["test-driver"].big == "true"`).Obj(),
						testingdra.MakeDeviceSubRequest("any", "test-deviceclass-1", 3).CELSelector("true").Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-fa-short-skip", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/big", "true").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa-short-skip", "claim-tmpl-fa-short-skip").
					Obj()).
				Obj(),
			skipDeviceCheck: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("3")},
			},
		},
		"Device constraints are pass-through and counted correctly": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-constraints", "ns1").
					DeviceRequest("gpu-1", "test-deviceclass-1", 1).
					DeviceRequest("gpu-2", "test-deviceclass-1", 1).
					WithDeviceConstraints([]string{"gpu-1", "gpu-2"}, "numa-node").
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-constraints", "claim-tmpl-constraints").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"FirstAvailable returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-first", "ns1").
					FirstAvailableRequest("req", "test-deviceclass-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-first", "claim-tmpl-first").
					Obj()).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: false},
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0), "", ""),
			},
		},
		"Exactly and FirstAvailable are nil returns error": {
			extraObjects: []runtime.Object{
				&resourcev1.ResourceClaimTemplate{
					Name: "claim-tmpl-empty", Namespace: "ns1",
					Spec: resourcev1.ResourceClaimTemplateSpec{
						Spec: resourcev1.ResourceClaimSpec{
							Devices: resourcev1.DeviceClaim{
								Requests: []resourcev1.DeviceRequest{
									{Name: "req"},
								},
							},
						},
					},
				},
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-empty", "claim-tmpl-empty").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0), "", ""),
			},
		},
		"AdminAccess request with AllocationMode All returns the CEL evaluation error before its first matching device": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].value == "yes"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/value", "yes").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					nil, "",
				),
			},
		},
		"AdminAccess request with AllocationMode All needs at least one matching device": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"AdminAccess request with AllocationMode All keeps its first matching device from a later request": {
			extraObjects: []runtime.Object{
				// admin-all holds dev-a, so only-a cannot take it.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`true`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"AdminAccess request with AllocationMode All keeps the shortage when a later request needs one of its devices": {
			extraObjects: []runtime.Object{
				// kube-scheduler gives admin-all both dev-c and dev-d, so only-d cannot fit.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("a-or-b", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id in ["a", "b"]`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].id in ["c", "d"]`).
					DeviceRequest("only-d", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "d"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Device("dev-d").
					Attribute("test-driver/id", "d").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"AdminAccess request with AllocationMode All keeps the shortage when an earlier request needs one of its devices": {
			extraObjects: []runtime.Object{
				// kube-scheduler cannot give admin-all dev-b once a-or-b holds it, and
				// only-a needs dev-a.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("a-or-b", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id in ["a", "b"]`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].id in ["b", "c"]`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"AdminAccess request with AllocationMode All keeps the shortage when it matches no device": {
			extraObjects: []runtime.Object{
				// kube-scheduler needs at least one device for admin-all.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("a-or-b", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id in ["a", "b"]`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].id == "z"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"AdminAccess request with AllocationMode All lets the search fit the other requests around its devices": {
			extraObjects: []runtime.Object{
				// The search gives back dev-c when only-a cannot fit, and kube-scheduler gives
				// the requests dev-b, dev-c and dev-a.
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin-all", "ns1").
					DeviceRequest("a-or-b", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id in ["a", "b"]`).
					DeviceRequest("admin-all", "test-deviceclass-1", 0).
					AllocationModeAll().
					WithAdminAccess(true).
					WithCELSelectors(`device.attributes["test-driver"].id == "c"`).
					DeviceRequest("only-a", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-admin-all", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-a").
					Attribute("test-driver/id", "a").
					Device("dev-b").
					Attribute("test-driver/id", "b").
					Device("dev-c").
					Attribute("test-driver/id", "c").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin-all", "claim-tmpl-admin-all").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"AdminAccess request is skipped with zero quota": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-admin", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithAdminAccess(true).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-admin", "claim-tmpl-admin").
					Obj()).
				Obj(),
		},
		"Mixed AdminAccess and normal requests counts only normal": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-mixed", "ns1").
					DeviceRequest("normal-req", "test-deviceclass-1", 2).
					DeviceRequest("admin-req", "test-deviceclass-1", 1).
					WithAdminAccess(true).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-mixed", "claim-tmpl-mixed").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"CEL selectors with nonexistent DeviceClass returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-noclass", "ns1").
					DeviceRequest("req", "nonexistent-class", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeResourceSlice("slice-noclass", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-noclass", "claim-tmpl-noclass").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotFound(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("resourceClaimTemplateName"),
					"",
				),
			},
		},
		"A request on a nonexistent DeviceClass returns error": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotFound(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "deviceClassName"),
					"",
				),
			},
		},
		"A request on a nonexistent DeviceClass is charged when skipDeviceCheck is true": {
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					Obj()).
				Obj(),
			skipDeviceCheck: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("2")},
			},
		},
		"A prioritized list with a nonexistent fallback DeviceClass returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-fa-noclass", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("r",
						testingdra.MakeDeviceSubRequest("fast", "test-deviceclass-1", 1).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "gpu-class", 1).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-fa", "claim-tmpl-fa-noclass").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotFound(
					field.NewPath("spec", "podSets").
						Index(0).
						Child("template", "spec", "resourceClaims").
						Index(0).
						Child("devices", "requests").
						Index(0).
						Child("firstAvailable").
						Index(1).
						Child("deviceClassName"),
					"",
				),
			},
		},
		"CEL selectors with empty DeviceClassName succeeds": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nodc", "ns1").
					DeviceRequest("req", "", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeResourceSlice("slice-nodc", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-nodc", "claim-tmpl-nodc").
					Obj()).
				Obj(),
		},
		"Device config is pass-through and counted correctly": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-config", "ns1").
					DeviceRequest("req", "test-deviceclass-1", 1).
					WithDeviceConfig("req", "", nil).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-config", "claim-tmpl-config").
					Obj()).
				Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {"res-1": resource.MustParse("1")},
			},
		},
		"AllocationMode All on an excluded DeviceClass is not charged": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic", "ns1").
					DeviceRequest("nic", "nic.example.com", 0).
					AllocationModeAll().
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("nic.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			want:     map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"ExactCount on an unmapped excluded DeviceClass is not charged": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-channel", "ns1").
					DeviceRequest("channel", "channel.example.com", 1).
					Obj(),
				testingdra.MakeDeviceClass("channel.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-channel", "claim-tmpl-channel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"channel.example.com"},
		},
		"Excluded DeviceClass that does not exist returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-channel", "ns1").
					DeviceRequest("channel", "channel.example.com", 1).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-channel", "claim-tmpl-channel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"channel.example.com"},
			wantErr: field.ErrorList{
				field.NotFound(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "deviceClassName"),
					"",
				),
			},
		},
		"Excluded DeviceClass is rejected as unmapped with the KueueDRAExcludeDeviceClasses gate off": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-channel", "ns1").
					DeviceRequest("channel", "channel.example.com", 1).
					Obj(),
				testingdra.MakeDeviceClass("channel.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-channel", "claim-tmpl-channel").
					Obj()).
				Obj(),
			excluded:     []corev1.ResourceName{"channel.example.com"},
			featureGates: map[featuregate.Feature]bool{features.KueueDRAExcludeDeviceClasses: false},
			wantErr: field.ErrorList{
				field.NotFound(field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("resourceClaimTemplateName"), ""),
			},
		},
		"Unmapped DeviceClass missing from the exclude list returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-channel", "ns1").
					DeviceRequest("channel", "channel.example.com", 1).
					Obj(),
				testingdra.MakeDeviceClass("channel.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-channel", "claim-tmpl-channel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			wantErr: field.ErrorList{
				field.NotFound(field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("resourceClaimTemplateName"), ""),
			},
		},
		"CEL selector on an excluded DeviceClass skips the ResourceSlice check": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-cel", "ns1").
					DeviceRequest("nic", "nic.example.com", 2).
					WithCELSelectors(`device.driver == "nic-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("nic.example.com").Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-cel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			want:     map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"Invalid CEL selector on an excluded DeviceClass returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-badcel", "ns1").
					DeviceRequest("nic", "nic.example.com", 1).
					WithCELSelectors("this is not valid CEL!!!").
					Obj(),
				testingdra.MakeDeviceClass("nic.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-badcel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0).Child("exactly", "selectors"),
					"",
					"",
				),
			},
		},
		"firstAvailable whose alternatives are all excluded is not charged with the prioritized-list gate off": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-fa", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("nic",
						testingdra.MakeDeviceSubRequest("all", "nic-a.example.com", 0).AllocationModeAll().Obj(),
						testingdra.MakeDeviceSubRequest("one", "nic-b.example.com", 1).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("nic-a.example.com").Obj(),
				testingdra.MakeDeviceClass("nic-b.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-fa").
					Obj()).
				Obj(),
			excluded:     []corev1.ResourceName{"nic-a.example.com", "nic-b.example.com"},
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: false},
			want:         map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"firstAvailable whose alternatives are all excluded still compiles their CEL selectors": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-fa-badcel", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("nic",
						testingdra.MakeDeviceSubRequest("one", "nic-a.example.com", 1).CELSelector("this is not valid CEL!!!").Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("nic-a.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-fa-badcel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic-a.example.com"},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "podSets").
						Index(0).
						Child("template", "spec", "resourceClaims").
						Index(0).
						Child("devices", "requests").
						Index(0).
						Child("firstAvailable").
						Index(0).
						Child("selectors"),
					"",
					"",
				),
			},
		},
		"firstAvailable mixing an excluded and a mapped DeviceClass returns error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-mixed-fa", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
						testingdra.MakeDeviceSubRequest("nic", "nic-a.example.com", 1).Obj(),
						testingdra.MakeDeviceSubRequest("gpu", "test-deviceclass-1", 1).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("nic-a.example.com").Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-mixed", "claim-tmpl-mixed-fa").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic-a.example.com"},
			wantErr: field.ErrorList{
				field.NotFound(
					field.NewPath("spec", "podSets").
						Index(0).
						Child("template", "spec", "resourceClaims").
						Index(0).
						Child("devices", "requests").
						Index(0).
						Child("firstAvailable").
						Index(0).
						Child("deviceClassName"),
					"",
				),
			},
		},
		"Excluded request does not hide a mapped request in the same ResourceClaimTemplate": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-gpu", "ns1").
					DeviceRequest("nic", "nic.example.com", 0).
					AllocationModeAll().
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeResourceSlice("slice-1", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Obj(),
				testingdra.MakeDeviceClass("nic.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-nic-gpu", "claim-tmpl-nic-gpu").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			want:     map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("1")}},
		},
		"Excluded request does not skip the ResourceSlice check of a mapped request in the same ResourceClaimTemplate": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-gpu", "ns1").
					DeviceRequest("nic", "nic.example.com", 0).
					AllocationModeAll().
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.driver == "test-driver"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("nic.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-nic-gpu", "claim-tmpl-nic-gpu").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic.example.com"},
			wantErr: field.ErrorList{
				field.InternalError(
					field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(1).Child("exactly", "selectors"),
					errors.New(""),
				),
			},
		},
		"firstAvailable whose alternatives are all excluded is not charged with the prioritized-list gate on": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-fa", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("nic",
						testingdra.MakeDeviceSubRequest("all", "nic-a.example.com", 0).AllocationModeAll().Obj(),
						testingdra.MakeDeviceSubRequest("one", "nic-b.example.com", 1).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("nic-a.example.com").Obj(),
				testingdra.MakeDeviceClass("nic-b.example.com").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-fa").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic-a.example.com", "nic-b.example.com"},
			want:     map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"firstAvailable whose alternatives are all excluded skips the CEL device check": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim-tmpl-nic-fa-cel", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("nic",
						testingdra.MakeDeviceSubRequest("a", "nic-a.example.com", 1).CELSelector(`device.attributes["test-driver"].nic == "true"`).Obj(),
						testingdra.MakeDeviceSubRequest("b", "nic-b.example.com", 1).CELSelector(`device.attributes["test-driver"].nic == "true"`).Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingdra.MakeDeviceClass("nic-a.example.com").Obj(),
				testingdra.MakeDeviceClass("nic-b.example.com").Obj(),
				testingdra.MakeResourceSlice("slice-no-nic", "test-driver").
					Pool("pool-1", 1, 1).
					Device("dev-0").
					Attribute("test-driver/nic", "false").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("req-1", "claim-tmpl-1").
					ResourceClaimTemplate("req-nic", "claim-tmpl-nic-fa-cel").
					Obj()).
				Obj(),
			excluded: []corev1.ResourceName{"nic-a.example.com", "nic-b.example.com"},
			want:     map[kueue.PodSetReference]corev1.ResourceList{"main": {"res-1": resource.MustParse("2")}},
		},
		"CEL node scope: exactly: nodeSelector excludes node with CEL error (error slice listed first)": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				// Name "a-slice-b" sorts before "z-slice-a" in fake client listing.
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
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
		"CEL node scope: firstAvailable: nodeSelector excludes node with CEL error": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: true},
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
						testingdra.MakeDeviceSubRequest("preferred", "test-deviceclass-1", 1).
							CELSelector(`device.attributes["test-driver"].tier == "fast"`).
							Obj(),
						testingdra.MakeDeviceSubRequest("fallback", "test-deviceclass-1", 1).
							CELSelector(`device.driver == "test-driver"`).
							Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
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
		"CEL node scope: exactly: required nodeAffinity excludes node with CEL error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key:      "pool",
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"a"},
						}},
					}}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"CEL node scope: exactly: untolerated taint does not exclude node, so its CEL error is preserved": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Taints(corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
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
		"CEL node scope: exactly: tolerated taint keeps node allowed and preserves CEL error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Taints(corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				testingdra.MakeResourceSlice("a-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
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
		"CEL node scope: exactly: both nodes allowed preserves CEL error regardless of listing order": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Obj(),
				testingdra.MakeResourceSlice("a-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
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
		"CEL node scope: firstAvailable: both nodes allowed preserves CEL error": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: true},
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
						testingdra.MakeDeviceSubRequest("preferred", "test-deviceclass-1", 1).
							CELSelector(`device.attributes["test-driver"].tier == "fast"`).
							Obj(),
						testingdra.MakeDeviceSubRequest("fallback", "test-deviceclass-1", 1).
							CELSelector(`device.driver == "test-driver"`).
							Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Obj(),
				testingdra.MakeResourceSlice("a-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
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
		"CEL node scope: exactly: podSpec.NodeName excludes other node with CEL error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Obj(),
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeName("node-a").
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"CEL node scope: exactly: devices split across two allowed nodes do not satisfy single-pod count": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 2).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Obj(),
				testingdra.MakeResourceSlice("slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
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
		"CEL node scope: exactly: AllNodes slice satisfies allowed node": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("a-slice-b", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Obj(),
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
		"CEL node scope: exactly: AllNodes slice with CEL error listed before the node's own slice is evaluated first": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("a-slice-all", "test-driver").
					Pool("shared", 1, 1).
					AllNodes().
					Device("dev-shared").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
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
		"CEL node scope: exactly: node's own slice listed before an AllNodes slice with CEL error is evaluated first": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("a-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-all", "test-driver").
					Pool("shared", 1, 1).
					AllNodes().
					Device("dev-shared").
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
		"CEL node scope: exactly: ResourceSlice NodeSelector filters devices per node": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("zone", "us-west").Obj(),
				testingnode.MakeNode("node-b").Label("zone", "us-east").Obj(),
				testingdra.MakeResourceSlice("a-slice-east", "test-driver").
					Pool("east", 1, 1).
					NodeSelector(&corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "zone",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"us-east"},
							}},
						}},
					}).
					Device("dev-east").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-west", "test-driver").
					Pool("west", 1, 1).
					NodeSelector(&corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "zone",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"us-west"},
							}},
						}},
					}).
					Device("dev-west").
					Attribute("test-driver/tier", "slow").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"zone": "us-west"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			want: wantSingleGPU,
		},
		"CEL node scope: exactly: PerDeviceNodeSelection evaluates every device of a slice that reaches the node": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("per-device-slice", "test-driver").
					Pool("shared-pool", 1, 1).
					ClearNodeName().
					PerDeviceNodeSelection(true).
					Device("dev-b").
					DeviceNodeName("node-b").
					Device("dev-a").
					DeviceNodeName("node-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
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
		"CEL node scope: exactly: PerDeviceNodeSelection matching device assigned to another node is a shortage": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("per-device-slice", "test-driver").
					Pool("shared-pool", 1, 1).
					ClearNodeName().
					PerDeviceNodeSelection(true).
					Device("dev-b").
					DeviceNodeName("node-b").
					Attribute("test-driver/tier", "slow").
					Device("dev-a").
					DeviceNodeName("node-a").
					Attribute("test-driver/tier", "fast").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"pool": "a"}).
					ResourceClaimTemplate("gpu", "claim").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.InternalError(exactlyErrPath, errors.New("")),
			},
		},
		"CEL node scope: exactly: PerDeviceNodeSelection matching device assigned to the allowed node is charged": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingnode.MakeNode("node-b").Label("pool", "b").Obj(),
				testingdra.MakeResourceSlice("per-device-slice", "test-driver").
					Pool("shared-pool", 1, 1).
					ClearNodeName().
					PerDeviceNodeSelection(true).
					Device("dev-b").
					DeviceNodeName("node-b").
					Attribute("test-driver/tier", "fast").
					Device("dev-a").
					DeviceNodeName("node-a").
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
		"CEL node scope: exactly: succeeds when one allowed node fits and another allowed node simply does not match": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Obj(),
				testingdra.MakeResourceSlice("a-slice-fast", "test-driver").
					Pool("node-b", 1, 1).
					NodeName("node-b").
					Device("dev-b").
					Attribute("test-driver/tier", "fast").
					Obj(),
				testingdra.MakeResourceSlice("z-slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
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
		"CEL node scope: exactly: matching device only on a NoSchedule-tainted node is not a shortage": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Taints(corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}).Obj(),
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
		"CEL node scope: firstAvailable: matching device only on a NoSchedule-tainted node is not a shortage": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: true},
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
						testingdra.MakeDeviceSubRequest("preferred", "test-deviceclass-1", 1).
							CELSelector(`device.attributes["test-driver"].tier == "fast"`).
							Obj(),
						testingdra.MakeDeviceSubRequest("fallback", "test-deviceclass-1", 1).
							CELSelector(`device.driver == "test-driver"`).
							Obj(),
					).Obj()).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Obj(),
				testingnode.MakeNode("node-b").Taints(corev1.Taint{Key: "dedicated", Value: "other", Effect: corev1.TaintEffectNoSchedule}).Obj(),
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
		"CEL node scope: exactly: no allowed nodes returns shortage error": {
			extraObjects: []runtime.Object{
				utiltesting.MakeResourceClaimTemplate("claim", "ns1").
					DeviceRequest("gpu", "test-deviceclass-1", 1).
					WithCELSelectors(`device.attributes["test-driver"].tier == "slow"`).
					Obj(),
				testingdra.MakeDeviceClass("test-deviceclass-1").Obj(),
				testingnode.MakeNode("node-a").Label("pool", "a").Obj(),
				testingdra.MakeResourceSlice("slice-a", "test-driver").
					Pool("node-a", 1, 1).
					NodeName("node-a").
					Device("dev-a").
					Attribute("test-driver/tier", "slow").
					Obj(),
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
			features.SetFeatureGateDuringTest(t, features.KueueDRAExcludeDeviceClasses, true)
			for fg, on := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, fg, on)
			}
			mappings := []configapi.DeviceClassMapping{
				{
					Name:             corev1.ResourceName("res-1"),
					DeviceClassNames: []corev1.ResourceName{"test-deviceclass-1", "gpu-class"},
				},
				{
					Name:             corev1.ResourceName("res-2"),
					DeviceClassNames: []corev1.ResourceName{"test-deviceclass-2"},
				},
			}
			if tc.mappings != nil {
				mappings = tc.mappings
			}
			testMapper := NewResourceMapper()
			if err := testMapper.PopulateFromConfiguration(mappings); err != nil {
				t.Fatalf("Failed to initialize DRA mapper: %v", err)
			}

			objs := []client.Object{tmpl, claim, testingnode.MakeNode("fake-node").Obj()}
			if tc.extraObjects != nil {
				for _, o := range tc.extraObjects {
					objs = append(objs, o.(client.Object))
				}
			}
			baseClient := utiltesting.NewClientBuilder().
				WithIndex(&resourcev1.ResourceSlice{}, "spec.driver", func(obj client.Object) []string {
					return []string{obj.(*resourcev1.ResourceSlice).Spec.Driver}
				}).
				WithObjects(objs...).Build()

			ctx, _ := utiltesting.ContextWithLog(t)
			testMapper.SetExcludedDeviceClasses(tc.excluded)
			sliceCache := NewResourceSliceCache(baseClient)
			got, err := GetResourceRequestsForResourceClaimTemplates(ctx, baseClient, sliceCache, testMapper, tc.workload, tc.skipDeviceCheck)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("GetResourceRequestsForResourceClaimTemplates() error mismatch (-want +got):\n%s", diff)
			}

			if err == nil {
				if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("GetResourceRequestsForResourceClaimTemplates() result mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestChargesForClaimSpec(t *testing.T) {
	mapper := NewResourceMapper()
	if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/gpu",
		DeviceClassNames: []corev1.ResourceName{"fast.example.com", "slow.example.com"},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}

	cases := map[string]struct {
		spec         resourcev1.ResourceClaimSpec
		featureGates map[featuregate.Feature]bool
		wantLogical  map[corev1.ResourceName]resources.Amount
		wantErr      field.ErrorList
	}{
		"exactly requests on one class add up": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeDeviceRequest("r0", "fast.example.com", 2).Obj(),
					testingdra.MakeDeviceRequest("r1", "fast.example.com", 3).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(5)},
		},
		"an exactly sum past MaxInt64 stays exact": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeDeviceRequest("r0", "fast.example.com", math.MaxInt64).Obj(),
					testingdra.MakeDeviceRequest("r1", "fast.example.com", math.MaxInt64).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(math.MaxInt64).MulInt64(2)},
		},
		"with the gate off a prioritized list is still refused": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeFirstAvailableRequest("r", testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 1).Obj()).Obj(),
				).
				Build(),
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationPrioritizedList: false},
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("devices", "requests").Index(0), nil, ""),
			},
		},
		"independent requests add their own counts": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeFirstAvailableRequest("r0",
						testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 3).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "slow.example.com", 3).Obj(),
					).Obj(),
					testingdra.MakeFirstAvailableRequest("r1",
						testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 5).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "slow.example.com", 5).Obj(),
					).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(8)},
		},
		"a request whose alternatives differ in count refuses the whole claim": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeFirstAvailableRequest("r0",
						testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 2).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "slow.example.com", 2).Obj(),
					).Obj(),
					testingdra.MakeFirstAvailableRequest("r1",
						testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 1).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "slow.example.com", 3).Obj(),
					).Obj(),
				).
				Build(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("devices", "requests").Index(1).Child("firstAvailable").Index(1).Child("count"), nil, ""),
			},
		},
		"an Exactly request beside a prioritized list is counted once each": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeDeviceRequest("r0", "fast.example.com", 2).Obj(),
					testingdra.MakeFirstAvailableRequest("r1",
						testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 4).Obj(),
						testingdra.MakeDeviceSubRequest("slow", "slow.example.com", 4).Obj(),
					).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(6)},
		},
		"a sum past the int64 range is kept exactly rather than saturated": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeFirstAvailableRequest("r0", testingdra.MakeDeviceSubRequest("fast", "fast.example.com", math.MaxInt64).Obj()).Obj(),
					testingdra.MakeFirstAvailableRequest("r1", testingdra.MakeDeviceSubRequest("fast", "fast.example.com", 1).Obj()).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(math.MaxInt64).AddInt64(1)},
		},
		// The claim is charged the sum of the per-request counts, so 1+4+7+6+9,
		// whatever alternative each request ends up with.
		"five requests with several alternatives each charge the sum of their counts": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeFirstAvailableRequest("r0", testingdra.MakeDeviceSubRequest("a", "fast.example.com", 1).Obj()).Obj(),
					testingdra.MakeFirstAvailableRequest("r1",
						testingdra.MakeDeviceSubRequest("a", "fast.example.com", 4).Obj(),
						testingdra.MakeDeviceSubRequest("b", "slow.example.com", 4).Obj(),
					).Obj(),
					testingdra.MakeFirstAvailableRequest("r2",
						testingdra.MakeDeviceSubRequest("a", "fast.example.com", 7).Obj(),
						testingdra.MakeDeviceSubRequest("b", "slow.example.com", 7).Obj(),
						testingdra.MakeDeviceSubRequest("c", "fast.example.com", 7).Obj(),
					).Obj(),
					testingdra.MakeFirstAvailableRequest("r3",
						testingdra.MakeDeviceSubRequest("a", "fast.example.com", 6).Obj(),
						testingdra.MakeDeviceSubRequest("b", "slow.example.com", 6).Obj(),
					).Obj(),
					testingdra.MakeFirstAvailableRequest("r4",
						testingdra.MakeDeviceSubRequest("a", "fast.example.com", 9).Obj(),
						testingdra.MakeDeviceSubRequest("b", "slow.example.com", 9).Obj(),
						testingdra.MakeDeviceSubRequest("c", "fast.example.com", 9).Obj(),
						testingdra.MakeDeviceSubRequest("d", "slow.example.com", 9).Obj(),
					).Obj(),
				).
				Build(),
			wantLogical: map[corev1.ResourceName]resources.Amount{"example.com/gpu": resources.NewAmount(27)},
		},
		"an empty firstAvailable is reported against firstAvailable, not as a missing exactly": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					resourcev1.DeviceRequest{
						Name:           "r",
						FirstAvailable: []resourcev1.DeviceSubRequest{},
					},
				).
				Build(),
			wantErr: field.ErrorList{
				field.Required(field.NewPath("devices", "requests").Index(0).Child("firstAvailable"), ""),
			},
		},
		"an unmapped Exactly DeviceClass sets deviceClassNotFound origin": {
			spec: utiltesting.NewResourceClaimSpecBuilder().
				DeviceRequests(
					testingdra.MakeDeviceRequest("r0", "unmapped.example.com", 1).Obj(),
				).
				Build(),
			wantErr: field.ErrorList{
				field.NotFound(field.NewPath("devices", "requests").Index(0).Child("exactly", "deviceClassName"), corev1.ResourceName("unmapped.example.com")).WithOrigin(deviceClassNotFoundError),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for fg, on := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, fg, on)
			}
			got, gotErr := chargesForClaimSpec(&tc.spec, mapper)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("chargesForClaimSpec() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantLogical, got, cmp.Comparer(resources.Amount.Equal)); diff != "" {
				t.Errorf("logical charges (-want +got):\n%s", diff)
			}
		})
	}
}
