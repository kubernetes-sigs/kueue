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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2/ktesting"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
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
				if _, errs := DetermineCapacityResourcesForWorkload(ctx, cl, NewResourceSliceCache(cl), mapper, wl); len(errs) > 0 {
					b.Fatalf("DetermineCapacityResourcesForWorkload failed: %v", errs)
				}
			}
		})
	}
}

func TestDetermineCapacityResourcesForWorkloadFirstAvailable(t *testing.T) {
	const (
		driver = "netint.com"
		pixel  = "pixel"
	)
	quadraClass := testingdra.MakeDeviceClass("quadra.netint.com").CELSelector(`device.attributes["netint.com"].type == "quadra"`).Obj()
	loganClass := testingdra.MakeDeviceClass("logan.netint.com").CELSelector(`device.attributes["netint.com"].type == "logan"`).Obj()
	quadraPolicy := &resourcev1.CapacityRequestPolicy{
		Default:    new(resource.MustParse("230400")),
		ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("230400")), Step: new(resource.MustParse("230400"))},
	}
	quadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").DeviceCapacity(pixel, "8294400", quadraPolicy).AllowMultipleAllocations(true).
		Device("quadra-1").Attribute("type", "quadra").DeviceCapacity(pixel, "8294400", quadraPolicy).AllowMultipleAllocations(true).
		Obj()
	smallQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").DeviceCapacity(pixel, "8294400", quadraPolicy).AllowMultipleAllocations(true).
		Device("quadra-1").Attribute("type", "quadra").
		DeviceCapacity(pixel, "8294400", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("230400")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("230400")), Max: new(resource.MustParse("230400"))},
		}).
		AllowMultipleAllocations(true).
		Obj()
	loganSlice := testingdra.MakeResourceSlice("logan", driver).
		Pool("logan", 1, 1).
		Device("logan-0").Attribute("type", "logan").
		DeviceCapacity(pixel, "8294400", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("307200")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("307200")), Step: new(resource.MustParse("307200"))},
		}).
		AllowMultipleAllocations(true).
		Obj()

	mapper := NewResourceMapper()
	if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/netint-pixel",
		DeviceClassNames: []corev1.ResourceName{"quadra.netint.com", "logan.netint.com"},
		Sources: []configapi.DeviceClassSourceConfig{{Capacity: &configapi.DeviceClassCapacitySource{
			Name:           pixel,
			Driver:         driver,
			DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
		}}},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}

	allDevices := resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}}
	twoDimensionMapper := NewResourceMapper()
	if err := twoDimensionMapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/netint-units",
		DeviceClassNames: []corev1.ResourceName{"quadra.netint.com", "logan.netint.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "memory", Driver: driver, DeviceSelector: allDevices}},
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "cores", Driver: driver, DeviceSelector: allDevices}},
		},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}
	loganOnlyMapper := NewResourceMapper()
	if err := loganOnlyMapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/netint-pixel",
		DeviceClassNames: []corev1.ResourceName{"quadra.netint.com", "logan.netint.com"},
		Sources: []configapi.DeviceClassSourceConfig{{Capacity: &configapi.DeviceClassCapacitySource{
			Name:           pixel,
			Driver:         driver,
			DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["netint.com"].type == "logan"`}},
		}}},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}
	fractionalPolicy := &resourcev1.CapacityRequestPolicy{
		Default:    new(resource.MustParse("1")),
		ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("1"))},
	}
	fractionalQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").
		DeviceCapacity("memory", "1500m", fractionalPolicy).DeviceCapacity("cores", "1500m", fractionalPolicy).AllowMultipleAllocations(true).
		Obj()
	fractionalLoganSlice := testingdra.MakeResourceSlice("logan", driver).
		Pool("logan", 1, 1).
		Device("logan-0").Attribute("type", "logan").
		DeviceCapacity("memory", "1500m", fractionalPolicy).DeviceCapacity("cores", "1500m", fractionalPolicy).AllowMultipleAllocations(true).
		Obj()
	unbalancedQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").DeviceCapacity("memory", "10", nil).DeviceCapacity("cores", "1", nil).AllowMultipleAllocations(true).
		Device("quadra-1").Attribute("type", "quadra").DeviceCapacity("memory", "1", nil).DeviceCapacity("cores", "10", nil).AllowMultipleAllocations(true).
		Obj()
	largeLoganSlice := testingdra.MakeResourceSlice("logan", driver).
		Pool("logan", 1, 1).
		Device("logan-0").Attribute("type", "logan").DeviceCapacity("memory", "20", nil).DeviceCapacity("cores", "20", nil).AllowMultipleAllocations(true).
		Obj()

	tierMapper := NewResourceMapper()
	if err := tierMapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/netint-pixel",
		DeviceClassNames: []corev1.ResourceName{"logan.netint.com"},
		Sources: []configapi.DeviceClassSourceConfig{{Capacity: &configapi.DeviceClassCapacitySource{
			Name:           pixel,
			Driver:         driver,
			DeviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["netint.com"].tier == "covered"`}},
		}}},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}
	partlyCoveredLoganSlice := testingdra.MakeResourceSlice("logan", driver).
		Pool("logan", 1, 1).
		Device("logan-0").Attribute("type", "logan").Attribute("tier", "covered").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Device("logan-1").Attribute("type", "logan").Attribute("tier", "uncovered").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Obj()
	fractionalStepQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").
		DeviceCapacity(pixel, "1500m", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("100m")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("100m")), Step: new(resource.MustParse("100m"))},
		}).
		AllowMultipleAllocations(true).
		Obj()
	hugeStepQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").
		DeviceCapacity(pixel, "9000000000000000000", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("1")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("1")), Step: new(resource.MustParse("6000000000000000000"))},
		}).
		AllowMultipleAllocations(true).
		Obj()
	oneCoreQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").
		DeviceCapacity("cores", "1", nil).
		DeviceCapacity(pixel, "1500m", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("100m")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("100m")), Step: new(resource.MustParse("100m"))},
		}).
		AllowMultipleAllocations(true).
		Obj()
	loganNodeASlice := testingdra.MakeResourceSlice("logan-a", driver).
		Pool("logan-a", 1, 1).
		NodeName("node-a").
		Device("logan-0").Attribute("type", "logan").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Obj()
	loganNodeBSlice := testingdra.MakeResourceSlice("logan-b", driver).
		Pool("logan-b", 1, 1).
		NodeName("node-b").
		Device("logan-0").Attribute("type", "logan").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Obj()
	encoderClass := testingdra.MakeDeviceClass("encoder.example.com").CELSelector("true").Obj()
	encoderMapper := NewResourceMapper()
	if err := encoderMapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/netint-pixel",
		DeviceClassNames: []corev1.ResourceName{"encoder.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{{Capacity: &configapi.DeviceClassCapacitySource{
			Name:           pixel,
			Driver:         driver,
			DeviceSelector: allDevices,
		}}},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}
	otherDriverSlice := testingdra.MakeResourceSlice("other", "other.example.com").
		Pool("other", 1, 1).
		Device("other-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Obj()
	loganAllNodesSlice := testingdra.MakeResourceSlice("logan-shared", driver).
		Pool("logan-shared", 1, 1).
		AllNodes().
		Device("logan-shared-0").Attribute("type", "logan").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).
		Obj()
	fractionalDefaultQuadraSlice := testingdra.MakeResourceSlice("quadra", driver).
		Pool("quadra", 1, 1).
		Device("quadra-0").Attribute("type", "quadra").
		DeviceCapacity(pixel, "6", &resourcev1.CapacityRequestPolicy{
			Default:    new(resource.MustParse("3")),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("0")), Step: new(resource.MustParse("1500m"))},
		}).
		AllowMultipleAllocations(true).
		Obj()

	const alternativesPath = "spec.podSets[0].template.spec.resourceClaims[0].devices.requests[0].firstAvailable"

	cases := map[string]struct {
		mapper        *ResourceMapper
		slices        []client.Object
		alternatives  []resourcev1.DeviceSubRequest
		capacityGate  bool
		failFirstList bool
		want          map[kueue.PodSetReference]corev1.ResourceList
		wantErr       field.ErrorList
		wantErrDetail string
	}{
		"alternatives charged the same capacity are charged it once": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("921600")},
			},
		},
		"alternatives charged the same capacity with different counts are charged it once": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 2).CapacityRequests(map[string]string{pixel: "460800"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("921600")},
			},
		},
		"alternatives rounded to different capacities are refused": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[1]"}},
		},
		"an alternative no device serves is skipped": {
			slices: []client.Object{loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("614400")},
			},
		},
		"an alternative with fewer devices its policy accepts than its count is skipped": {
			slices: []client.Object{smallQuadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 2).CapacityRequests(map[string]string{pixel: "460800"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "614400"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("614400")},
			},
		},
		"an alternative asking for more than a device's capacity is skipped": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "9000000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("921600")},
			},
		},
		"an alternative whose capacity requests no single device serves is skipped": {
			mapper: twoDimensionMapper,
			slices: []client.Object{unbalancedQuadraSlice, largeLoganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"memory": "5", "cores": "5"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"memory": "6", "cores": "6"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-units": resource.MustParse("12")},
			},
		},
		"an alternative its devices serve but its capacity source does not cover is refused": {
			mapper: loganOnlyMapper,
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[0]"}},
		},
		"an alternative with a device its capacity source does not cover is refused": {
			mapper: tierMapper,
			slices: []client.Object{partlyCoveredLoganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[0]"}},
		},
		"a fractional range that kube-scheduler rounds differently by feature gate is refused": {
			slices: []client.Object{fractionalStepQuadraSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "1200m"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[0]"}},
		},
		"a request rounded past the int64 range is refused, not skipped": {
			slices: []client.Object{hugeStepQuadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "8000000000000000000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate:  true,
			wantErr:       field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[0]"}},
			wantErrDetail: "cannot be represented",
		},
		"a device that neither rounding mode can serve is skipped": {
			slices: []client.Object{oneCoreQuadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"cores": "5", pixel: "1200m"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("921600")},
			},
		},
		"an alternative whose devices are on different nodes is skipped": {
			slices: []client.Object{quadraSlice, loganNodeASlice, loganNodeBSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 2).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("691200")},
			},
		},
		"an alternative served by a driver without a capacity source is refused": {
			mapper: encoderMapper,
			slices: []client.Object{loganSlice, otherDriverSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("encoder", "encoder.example.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate:  true,
			wantErr:       field.ErrorList{{Type: field.ErrorTypeInvalid, Field: alternativesPath + "[0]"}},
			wantErrDetail: `driver "other.example.com"`,
		},
		"a fractional request that fits a fractional capacity is charged in whole units": {
			mapper: twoDimensionMapper,
			slices: []client.Object{fractionalQuadraSlice, fractionalLoganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"memory": "1200m", "cores": "1200m"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"memory": "1200m", "cores": "1200m"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-units": resource.MustParse("4")},
			},
		},
		"a device every node can reach counts for each node": {
			slices: []client.Object{loganNodeASlice, loganAllNodesSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 2).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("1200000")},
			},
		},
		"a device without a requested capacity does not serve the request": {
			slices: []client.Object{quadraSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"cores": "1", pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInternal, Field: alternativesPath}},
		},
		"a Default off the whole-unit step is accepted in both rounding modes": {
			slices: []client.Object{fractionalDefaultQuadraSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).Obj(),
			},
			capacityGate: true,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/netint-pixel": resource.MustParse("3")},
			},
		},
		"a failed ResourceSlice lookup is returned, not skipped": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate:  true,
			failFirstList: true,
			wantErr:       field.ErrorList{{Type: field.ErrorTypeInternal, Field: alternativesPath + "[0]"}},
			wantErrDetail: "transient list failure",
		},
		"a request no device serves is refused": {
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			capacityGate: true,
			wantErr:      field.ErrorList{{Type: field.ErrorTypeInternal, Field: alternativesPath}},
		},
		"the request is not charged capacity while the gate is disabled": {
			slices: []client.Object{quadraSlice, loganSlice},
			alternatives: []resourcev1.DeviceSubRequest{
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			},
			want: map[kueue.PodSetReference]corev1.ResourceList{},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.KueueDRAIntegrationPrioritizedListCapacity, tc.capacityGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			rct := utiltesting.MakeResourceClaimTemplate("encoder", "default").
				DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder", tc.alternatives...).Obj()).
				Obj()
			sliceLists := 0
			cl := utiltesting.NewClientBuilder().
				WithIndex(&resourcev1.ResourceSlice{}, "spec.driver", func(obj client.Object) []string {
					return []string{obj.(*resourcev1.ResourceSlice).Spec.Driver}
				}).
				WithObjects(append([]client.Object{quadraClass, loganClass, encoderClass, rct}, tc.slices...)...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*resourcev1.ResourceSliceList); ok {
							sliceLists++
							if tc.failFirstList && sliceLists == 1 {
								return errors.New("transient list failure")
							}
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()
			wl := utiltestingapi.MakeWorkload("wl", "default").Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "encoder", ResourceClaimTemplateName: new("encoder")},
			}

			caseMapper := mapper
			if tc.mapper != nil {
				caseMapper = tc.mapper
			}
			got, errs := DetermineCapacityResourcesForWorkload(ctx, cl, NewResourceSliceCache(cl), caseMapper, wl)
			if diff := cmp.Diff(tc.wantErr, errs, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("errors (-want +got):\n%s", diff)
			}
			if tc.wantErrDetail != "" && (len(errs) == 0 || !strings.Contains(errs[0].Detail, tc.wantErrDetail)) {
				t.Errorf("error detail = %v, want it to contain %q", errs, tc.wantErrDetail)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("charges (-want +got):\n%s", diff)
			}
		})
	}
}
