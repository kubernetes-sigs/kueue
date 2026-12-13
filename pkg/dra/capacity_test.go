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
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2/ktesting"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
)

func TestRoundToValidValues(t *testing.T) {
	tests := map[string]struct {
		value       string
		validValues []string
		want        string
		wantErr     bool
	}{
		"exact match": {
			value:       "20Gi",
			validValues: []string{"10Gi", "20Gi", "40Gi"},
			want:        "20Gi",
		},
		"round up to next": {
			value:       "15Gi",
			validValues: []string{"10Gi", "20Gi", "40Gi"},
			want:        "20Gi",
		},
		"below minimum rounds to first": {
			value:       "5Gi",
			validValues: []string{"10Gi", "20Gi", "40Gi"},
			want:        "10Gi",
		},
		"exceeds all values": {
			value:       "50Gi",
			validValues: []string{"10Gi", "20Gi", "40Gi"},
			wantErr:     true,
		},
		"single valid value exact": {
			value:       "80Gi",
			validValues: []string{"80Gi"},
			want:        "80Gi",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			vals := make([]resource.Quantity, len(tc.validValues))
			for i, v := range tc.validValues {
				vals[i] = resource.MustParse(v)
			}
			got, err := roundToValidValues(resource.MustParse(tc.value), vals)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %s", got.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !got.Equal(resource.MustParse(tc.want)) {
				t.Errorf("got %s, want %s", got.String(), tc.want)
			}
		})
	}
}

func TestRoundToValidRange(t *testing.T) {
	tests := map[string]struct {
		value   string
		min     string
		max     string
		step    string
		want    string
		wantErr bool
	}{
		"already aligned": {
			value: "20Gi",
			min:   "1Gi",
			max:   "80Gi",
			step:  "1Gi",
			want:  "20Gi",
		},
		"round up to step": {
			value: "15500Mi",
			min:   "1Gi",
			max:   "80Gi",
			step:  "1Gi",
			want:  "16Gi",
		},
		"below min rounds to min": {
			value: "500Mi",
			min:   "1Gi",
			max:   "80Gi",
			step:  "1Gi",
			want:  "1Gi",
		},
		"exceeds max after rounding": {
			value:   "81Gi",
			min:     "1Gi",
			max:     "80Gi",
			step:    "1Gi",
			wantErr: true,
		},
		"no step no rounding": {
			value: "15500Mi",
			min:   "1Gi",
			max:   "80Gi",
			want:  "15500Mi",
		},
		"step without min skips alignment": {
			value: "15500Mi",
			max:   "80Gi",
			step:  "1Gi",
			want:  "15500Mi",
		},
		"large step alignment": {
			value: "25Gi",
			min:   "10Gi",
			max:   "80Gi",
			step:  "20Gi",
			want:  "30Gi",
		},
		"exact step boundary": {
			value: "30Gi",
			min:   "10Gi",
			max:   "80Gi",
			step:  "20Gi",
			want:  "30Gi",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			vr := &resourcev1.CapacityRequestPolicyRange{}
			if tc.min != "" {
				vr.Min = new(resource.MustParse(tc.min))
			}
			if tc.max != "" {
				vr.Max = new(resource.MustParse(tc.max))
			}
			if tc.step != "" {
				vr.Step = new(resource.MustParse(tc.step))
			}
			got, err := roundToValidRange(resource.MustParse(tc.value), vr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %s", got.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !got.Equal(resource.MustParse(tc.want)) {
				t.Errorf("got %s, want %s", got.String(), tc.want)
			}
		})
	}
}

func TestComputeCapacityCharge(t *testing.T) {
	log := ktesting.NewLogger(t, ktesting.NewConfig())
	reqPath := field.NewPath("test")

	makeDevice := func(name string, capValue string, policy *resourcev1.CapacityRequestPolicy) resourcev1.Device {
		return resourcev1.Device{
			Name: name,
			Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
				"memory": {
					Value:         resource.MustParse(capValue),
					RequestPolicy: policy,
				},
			},
		}
	}
	ptrQty := func(s string) *resource.Quantity {
		return new(resource.MustParse(s))
	}

	tests := map[string]struct {
		matched         []resourcev1.Device
		count           int64
		explicitRequest *resource.Quantity
		wantCharge      string
		wantErrType     field.ErrorType
	}{
		"explicit request with single device": {
			matched:         []resourcev1.Device{makeDevice("gpu-0", "80Gi", nil)},
			count:           1,
			explicitRequest: ptrQty("20Gi"),
			wantCharge:      "20Gi",
		},
		"explicit request rounded up to ValidValues": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("20Gi")},
				}),
			},
			count:           1,
			explicitRequest: ptrQty("15Gi"),
			wantCharge:      "20Gi",
		},
		"explicit request rounded up is charged per device": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("20Gi")},
				}),
				makeDevice("gpu-1", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("20Gi")},
				}),
			},
			count:           2,
			explicitRequest: ptrQty("15Gi"),
			wantCharge:      "40Gi",
		},
		"no request uses device Default": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{Default: ptrQty("40Gi")}),
			},
			count:      1,
			wantCharge: "40Gi",
		},
		"heterogeneous Defaults uses max": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{Default: ptrQty("40Gi")}),
				makeDevice("gpu-1", "100Gi", &resourcev1.CapacityRequestPolicy{Default: ptrQty("10Gi")}),
			},
			count:      1,
			wantCharge: "40Gi",
		},
		"no capacity dimension returns InternalError": {
			matched:     []resourcev1.Device{{Name: "gpu-0"}},
			count:       1,
			wantErrType: field.ErrorTypeInternal,
		},
		"all policies reject returns Invalid not InternalError": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("20Gi")},
				}),
				makeDevice("gpu-1", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi"), resource.MustParse("30Gi")},
				}),
			},
			count:           1,
			explicitRequest: ptrQty("50Gi"),
			wantErrType:     field.ErrorTypeInvalid,
		},
		"mixed devices some without dimension all with-dimension reject": {
			matched: []resourcev1.Device{
				makeDevice("gpu-0", "80Gi", &resourcev1.CapacityRequestPolicy{
					ValidValues: []resource.Quantity{resource.MustParse("10Gi")},
				}),
				{Name: "gpu-1"},
			},
			count:           1,
			explicitRequest: ptrQty("50Gi"),
			wantErrType:     field.ErrorTypeInvalid,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := &deviceClassCapacityConfig{
				driver:       "gpu.example.com",
				resourceName: "memory",
			}
			result, errs := computeCapacityCharge(log, cfg, tc.matched, tc.count, tc.explicitRequest, reqPath)
			if tc.wantErrType != "" {
				if len(errs) == 0 {
					t.Fatalf("expected error type %s, got no error (result=%v)", tc.wantErrType, result)
				}
				if errs[0].Type != tc.wantErrType {
					t.Errorf("expected error type %s, got %s: %s", tc.wantErrType, errs[0].Type, errs[0].Detail)
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("unexpected error: %v", errs)
			}
			if result == nil {
				t.Fatal("expected non-nil result")
			}
			want := resource.MustParse(tc.wantCharge)
			if !result.Equal(want) {
				t.Errorf("got %s, want %s", result.String(), tc.wantCharge)
			}
		})
	}
}

func BenchmarkDetermineCapacityResourcesForWorkload(b *testing.B) {
	for _, devices := range []int{8, 64, 512} {
		b.Run(fmt.Sprintf("devices=%d", devices), func(b *testing.B) {
			objs := []client.Object{
				testingdra.MakeDeviceClass("vgpu.example.com").
					CELSelector("device.driver == 'gpu.example.com'").
					Obj(),
				utiltesting.MakeResourceClaimTemplate("vgpu", "default").
					DeviceRequest("gpu", "vgpu.example.com", 1).
					WithCapacityRequests(map[string]string{"memory": "15Gi"}).
					Obj(),
			}
			// Eight devices per node, as on a typical GPU node.
			for node := range devices / 8 {
				slice := testingdra.MakeResourceSlice(fmt.Sprintf("node-%d", node), "gpu.example.com").
					NodeName(fmt.Sprintf("node-%d", node)).
					Pool(fmt.Sprintf("node-%d", node), 1, 1)
				for dev := range 8 {
					slice = slice.Device(fmt.Sprintf("gpu-%d", dev)).
						DeviceCapacity("memory", "80Gi", &resourcev1.CapacityRequestPolicy{
							Default: new(resource.MustParse("10Gi")),
							ValidRange: &resourcev1.CapacityRequestPolicyRange{
								Min:  new(resource.MustParse("10Gi")),
								Step: new(resource.MustParse("10Gi")),
							},
						})
				}
				objs = append(objs, slice.Obj())
			}
			cl := utiltesting.NewClientBuilder().
				WithIndex(&resourcev1.ResourceSlice{}, "spec.driver", func(obj client.Object) []string {
					return []string{obj.(*resourcev1.ResourceSlice).Spec.Driver}
				}).
				WithObjects(objs...).
				Build()

			mapper := NewResourceMapper()
			if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
				Name:             "gpu.memory",
				DeviceClassNames: []corev1.ResourceName{"vgpu.example.com"},
				Sources: []configapi.DeviceClassSourceConfig{
					{Capacity: &configapi.DeviceClassCapacitySource{
						Name:   "memory",
						Driver: "gpu.example.com",
						DeviceSelector: resourcev1.DeviceSelector{
							CEL: &resourcev1.CELDeviceSelector{Expression: "device.driver == 'gpu.example.com'"},
						},
					}},
				},
			}}); err != nil {
				b.Fatalf("PopulateFromConfiguration failed: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl", "default").Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "gpu", ResourceClaimTemplateName: new("vgpu")},
			}

			ctx := b.Context()
			for b.Loop() {
				if _, errs := DetermineCapacityResourcesForWorkload(ctx, cl, NewResourceSliceCache(cl), mapper, wl, false); len(errs) > 0 {
					b.Fatalf("DetermineCapacityResourcesForWorkload failed: %v", errs)
				}
			}
		})
	}
}

func TestDetermineCapacityResourcesForWorkload_SkipDeviceCheck(t *testing.T) {
	const (
		namespace       = "default"
		deviceClassName = "vgpu.example.com"
		templateName    = "vgpu-template"
		quotaResource   = corev1.ResourceName("gpu-mem")
		validExpr       = "device.driver == 'gpu.example.com'"
		invalidCELExpr  = "device.driver =="
	)

	buildMapper := func(deviceSelectorExpr string) *ResourceMapper {
		t.Helper()
		mapper := NewResourceMapper()
		err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
			Name:             quotaResource,
			DeviceClassNames: []corev1.ResourceName{deviceClassName},
			Sources: []configapi.DeviceClassSourceConfig{{
				Capacity: &configapi.DeviceClassCapacitySource{
					Name:   "memory",
					Driver: "gpu.example.com",
					DeviceSelector: resourcev1.DeviceSelector{
						CEL: &resourcev1.CELDeviceSelector{Expression: deviceSelectorExpr},
					},
				},
			}},
		}})
		if err != nil {
			t.Fatalf("PopulateFromConfiguration failed: %v", err)
		}
		return mapper
	}

	tests := map[string]struct {
		count              int64
		capacityRequests   map[string]string
		requestExpr        string
		deviceSelectorExpr string
		skipDeviceCheck    bool
		want               map[kueue.PodSetReference]corev1.ResourceList
		wantErrField       string
	}{
		"explicit capacity request is charged when skipDeviceCheck is true": {
			count:              2,
			capacityRequests:   map[string]string{"memory": "8Gi"},
			requestExpr:        validExpr,
			deviceSelectorExpr: validExpr,
			skipDeviceCheck:    true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {
					quotaResource: resource.MustParse("16Gi"),
				},
			},
		},
		"missing explicit capacity request returns empty charges when skipDeviceCheck is true": {
			count:              1,
			requestExpr:        validExpr,
			deviceSelectorExpr: validExpr,
			skipDeviceCheck:    true,
			want:               map[kueue.PodSetReference]corev1.ResourceList{},
		},
		"fails without DeviceClass when skipDeviceCheck is false": {
			count:              1,
			capacityRequests:   map[string]string{"memory": "8Gi"},
			requestExpr:        validExpr,
			deviceSelectorExpr: validExpr,
			skipDeviceCheck:    false,
			wantErrField:       "spec.podSets[0].template.spec.resourceClaims[0].devices.requests[0]",
		},
		"invalid request CEL selector fails when skipDeviceCheck is true": {
			count:              1,
			capacityRequests:   map[string]string{"memory": "8Gi"},
			requestExpr:        invalidCELExpr,
			deviceSelectorExpr: validExpr,
			skipDeviceCheck:    true,
			wantErrField:       "spec.podSets[0].template.spec.resourceClaims[0].devices.requests[0].exactly.selectors[0].cel.expression",
		},
		"invalid capacity source deviceSelector CEL fails when skipDeviceCheck is true": {
			count:              1,
			capacityRequests:   map[string]string{"memory": "8Gi"},
			requestExpr:        validExpr,
			deviceSelectorExpr: invalidCELExpr,
			skipDeviceCheck:    true,
			wantErrField:       "spec.podSets[0].template.spec.resourceClaims[0].devices.requests[0][0].cel.expression",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			tmplBuilder := utiltesting.MakeResourceClaimTemplate(templateName, namespace).
				DeviceRequest("vgpu-req", deviceClassName, tc.count)
			if tc.requestExpr != "" {
				tmplBuilder = tmplBuilder.WithCELSelectors(tc.requestExpr)
			}
			if tc.capacityRequests != nil {
				tmplBuilder = tmplBuilder.WithCapacityRequests(tc.capacityRequests)
			}
			wl := utiltestingapi.MakeWorkload("wl", namespace).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("vgpu", templateName).
					Obj()).
				Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(tmplBuilder.Obj()).Build()
			mapper := buildMapper(tc.deviceSelectorExpr)

			got, errs := DetermineCapacityResourcesForWorkload(ctx, cl, NewResourceSliceCache(cl), mapper, wl, tc.skipDeviceCheck)
			if tc.wantErrField != "" {
				if len(errs) == 0 {
					t.Fatalf("expected error at field %q, got nil", tc.wantErrField)
				}
				if errs[0].Field != tc.wantErrField {
					t.Errorf("error field = %q, want %q (errs: %v)", errs[0].Field, tc.wantErrField, errs)
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("DetermineCapacityResourcesForWorkload() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
