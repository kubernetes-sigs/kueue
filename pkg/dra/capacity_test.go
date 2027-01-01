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
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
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
			cfg := deviceClassCapacityConfig{
				driver:       "gpu.example.com",
				resourceName: "memory",
			}
			source := capacitySourceMatch{config: cfg}
			usable := sets.New[deviceID]()
			for i := range tc.matched {
				dev := &tc.matched[i]
				id := deviceID{device: dev.Name}
				source.devices = append(source.devices, matchedDevice{id: id, Device: dev})
				usable.Insert(id)
			}
			charge, err := computeCapacityCharge(log, source, tc.explicitRequest, reqPath)
			if tc.wantErrType != "" {
				if err == nil || err.Type != tc.wantErrType {
					t.Fatalf("expected error type %s, got %v", tc.wantErrType, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			result := charge.maxCharge(log, usable, tc.count)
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

func TestDetermineCapacityResourcesForWorkload(t *testing.T) {
	const (
		driverA = "driver-a.example.com"
		driverB = "driver-b.example.com"
		pixel   = "pixel"
	)
	reqPath := field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0).Child("devices", "requests").Index(0)
	allDevices := resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}}
	modelX := resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["driver-a.example.com"].model == "x"`}}
	modelY := resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["driver-a.example.com"].model == "y"`}}
	mapper := NewResourceMapper()
	if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{
		Name:             "example.com/pixel",
		DeviceClassNames: []corev1.ResourceName{"a.example.com", "both.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: pixel, Driver: driverA, DeviceSelector: allDevices}},
			{Capacity: &configapi.DeviceClassCapacitySource{Name: pixel, Driver: driverB, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/single",
		DeviceClassNames: []corev1.ResourceName{"single.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: pixel, Driver: driverA, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/x",
		DeviceClassNames: []corev1.ResourceName{"xy.example.com", "partial.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "x", Driver: driverA, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/y",
		DeviceClassNames: []corev1.ResourceName{"xy.example.com", "y-on-a.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverA, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/shared-x",
		DeviceClassNames: []corev1.ResourceName{"shared.example.com", "partial-shared.example.com", "y-on-a.example.com", "y-on-b.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "x", Driver: driverA, DeviceSelector: allDevices}},
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "x", Driver: driverB, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/shared-y",
		DeviceClassNames: []corev1.ResourceName{"shared.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverA, DeviceSelector: allDevices}},
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverB, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/partial-y",
		DeviceClassNames: []corev1.ResourceName{"partial-shared.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverA, DeviceSelector: modelY}},
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverB, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/b-y",
		DeviceClassNames: []corev1.ResourceName{"y-on-b.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverB, DeviceSelector: allDevices}},
		},
	}, {
		Name:             "example.com/model-x",
		DeviceClassNames: []corev1.ResourceName{"disjoint.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "x", Driver: driverA, DeviceSelector: modelX}},
		},
	}, {
		Name:             "example.com/model-y",
		DeviceClassNames: []corev1.ResourceName{"disjoint.example.com", "partial.example.com"},
		Sources: []configapi.DeviceClassSourceConfig{
			{Capacity: &configapi.DeviceClassCapacitySource{Name: "y", Driver: driverA, DeviceSelector: modelY}},
		},
	}}); err != nil {
		t.Fatalf("PopulateFromConfiguration() = %v", err)
	}
	refuse50 := &resourcev1.CapacityRequestPolicy{
		Default:     new(resource.MustParse("20")),
		ValidValues: []resource.Quantity{resource.MustParse("20")},
	}
	roundUp := &resourcev1.CapacityRequestPolicy{
		Default:     new(resource.MustParse("80")),
		ValidValues: []resource.Quantity{resource.MustParse("80")},
	}
	roundPixel := &resourcev1.CapacityRequestPolicy{
		Default:    new(resource.MustParse("307200")),
		ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("307200")), Step: new(resource.MustParse("307200"))},
	}
	cases := map[string]struct {
		slices  []client.Object
		request resourcev1.DeviceRequest
		want    map[kueue.PodSetReference]corev1.ResourceList
		wantErr field.ErrorList
	}{
		"a class that reaches one driver is charged by that driver's sources": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "a.example.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("921600")},
			},
		},
		"a class that reaches two drivers is charged once, not once per driver": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("921600")},
			},
		},
		"a class that reaches two drivers is charged the larger driver charge": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", roundPixel).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("614400")},
			},
		},
		"the first driver has the larger charge": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", roundPixel).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("614400")},
			},
		},
		"devices of two drivers together serve the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", roundPixel).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 2).CapacityRequests(map[string]string{pixel: "600000"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("1228800")},
			},
		},
		"a device shortage is reported before a RequestPolicy refusal": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "single.example.com", 2).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) match but 2 requested"))},
		},
		"a driver whose RequestPolicy refuses the request is skipped": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("50")},
			},
		},
		"a skipped driver leaves a device shortage": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 2).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) accept the request but 2 requested"))},
		},
		"only devices whose RequestPolicy accepts the request serve the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).
					Device("a-1").DeviceCapacity(pixel, "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "single.example.com", 2).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) accept the request but 2 requested"))},
		},
		"accepting devices of two drivers together serve the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).
					Device("a-1").DeviceCapacity(pixel, "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 2).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("100")},
			},
		},
		"a driver whose devices lack the requested dimension is skipped": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/pixel": resource.MustParse("50")},
			},
		},
		"a device without a dimension the request does not ask for serves the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("d-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("d-1").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "xy.example.com", 2).CapacityRequests(map[string]string{"x": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {
					"example.com/x": resource.MustParse("100"),
					"example.com/y": resource.MustParse("200"),
				},
			},
		},
		"a device without a requested dimension does not serve the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", nil).AllowMultipleAllocations(true).
					Device("a-1").AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "single.example.com", 2).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) accept the request but 2 requested"))},
		},
		"a device with every requested dimension serves the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("d-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("d-1").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {
					"example.com/x": resource.MustParse("50"),
					"example.com/y": resource.MustParse("50"),
				},
			},
		},
		"devices that each have only one requested dimension do not serve the count": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("d-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).
					Device("d-1").DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 0 device(s) accept the request but 1 requested"))},
		},
		"devices with the same name in different pools are different devices": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("x-pool", driverA).
					Pool("x-pool", 1, 1).
					Device("d-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("y-pool", driverA).
					Pool("y-pool", 1, 1).
					Device("d-0").DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 0 device(s) accept the request but 1 requested"))},
		},
		"the errors of every driver are returned when no driver serves the request": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(reqPath, nil, `capacity request cannot be satisfied by any matched device's RequestPolicy for dimension "pixel"`),
				field.InternalError(reqPath, errors.New(`matched devices have no capacity dimension "pixel" for driver "driver-b.example.com"`)),
			},
		},
		"a request that every driver's RequestPolicy refuses is invalid": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity(pixel, "100", refuse50).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "both.example.com", 1).CapacityRequests(map[string]string{pixel: "50"}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(reqPath, nil, `capacity request cannot be satisfied by any matched device's RequestPolicy for dimension "pixel"`),
				field.Invalid(reqPath, nil, `capacity request cannot be satisfied by any matched device's RequestPolicy for dimension "pixel"`),
			},
		},
		"a request for more devices than match is retried": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity(pixel, "8294400", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("pixel", "a.example.com", 2).CapacityRequests(map[string]string{pixel: "921600"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) match but 2 requested"))},
		},
		"missing unrequested dimension on a usable driver cannot lower the charge": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-a.example.com", 1).CapacityRequests(map[string]string{"x": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New(`matched devices have no capacity dimension "y" for driver "driver-a.example.com"`))},
		},
		"devices refusing different dimensions leave a retryable shortage": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).
					Device("a-1").DeviceCapacity("x", "100", refuse50).DeviceCapacity("y", "100", roundUp).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 0 device(s) accept the request but 1 requested"))},
		},
		"drivers refusing different dimensions leave a retryable shortage": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", refuse50).DeviceCapacity("y", "100", roundUp).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "shared.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 0 device(s) accept the request but 1 requested"))},
		},
		"a driver refusing a requested dimension can lack an unrequested one": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-a.example.com", 1).CapacityRequests(map[string]string{"x": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/shared-x": resource.MustParse("50")},
			},
		},
		"a driver without a usable device contributes no charge": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).
					Device("a-1").DeviceCapacity("x", "100", refuse50).DeviceCapacity("y", "100", roundUp).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "shared.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/shared-x": resource.MustParse("50"), "example.com/shared-y": resource.MustParse("50")},
			},
		},
		"a device refusing y cannot raise the charge for x": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).
					Device("a-1").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/x": resource.MustParse("50"), "example.com/y": resource.MustParse("50")},
			},
		},
		"different drivers can set the maximum for each quota resource": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", roundUp).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "shared.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/shared-x": resource.MustParse("80"), "example.com/shared-y": resource.MustParse("80")},
			},
		},
		"disjoint selectors charge the dimensions of different devices": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "120", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "120", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "disjoint.example.com", 1).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/model-x": resource.MustParse("100"), "example.com/model-y": resource.MustParse("100")},
			},
		},
		"disjoint selectors charge both requested dimensions": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "120", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "120", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "disjoint.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/model-x": resource.MustParse("50"), "example.com/model-y": resource.MustParse("50")},
			},
		},
		"disjoint selectors still charge an omitted dimension": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "120", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "120", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "disjoint.example.com", 1).CapacityRequests(map[string]string{"x": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/model-x": resource.MustParse("50"), "example.com/model-y": resource.MustParse("100")},
			},
		},
		"a device outside the y selector can set the maximum x charge": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "y").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "x").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "partial.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/x": resource.MustParse("80"), "example.com/model-y": resource.MustParse("50")},
			},
		},
		"a refused y source does not lower the maximum x charge across drivers": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "partial-shared.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/shared-x": resource.MustParse("80"), "example.com/partial-y": resource.MustParse("50")},
			},
		},
		"a refused y source does not exclude a usable device on the same driver": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "partial.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/x": resource.MustParse("80")},
			},
		},
		"a y source without capacity data does not exclude a usable device outside its selector": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).
					Device("a-1").Attribute("model", "y").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "partial.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/x": resource.MustParse("80")},
			},
		},
		"a driver without a y source still needs to publish y": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-a.example.com", 2).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) accept the request but 2 requested"))},
		},
		"only the second driver publishes both requested dimensions": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-b.example.com", 2).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 1 device(s) accept the request but 2 requested"))},
		},
		"one driver refuses y and the other lacks y without a source for it": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-a.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New("insufficient matching devices for capacity request: 0 device(s) accept the request but 1 requested"))},
		},
		"a requested dimension without a source must still accept the amount": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", nil).DeviceCapacity("y", "100", nil).AllowMultipleAllocations(true).Obj(),
				testingdra.MakeResourceSlice("b", driverB).Pool("b", 1, 1).
					Device("b-0").DeviceCapacity("x", "100", roundUp).DeviceCapacity("y", "100", refuse50).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "y-on-a.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			want: map[kueue.PodSetReference]corev1.ResourceList{
				kueue.DefaultPodSetName: {"example.com/shared-x": resource.MustParse("50"), "example.com/y": resource.MustParse("50")},
			},
		},
		"a missing dimension keeps a policy refusal retryable": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").DeviceCapacity("x", "100", refuse50).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "xy.example.com", 1).CapacityRequests(map[string]string{"x": "50", "y": "50"}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(reqPath, nil, `capacity request cannot be satisfied by any matched device's RequestPolicy for dimension "x"`),
				field.InternalError(reqPath, errors.New(`matched devices have no capacity dimension "y" for driver "driver-a.example.com"`)),
			},
		},
		"an unmatched source names its driver and dimension": {
			slices: []client.Object{
				testingdra.MakeResourceSlice("a", driverA).Pool("a", 1, 1).
					Device("a-0").Attribute("model", "x").DeviceCapacity("x", "100", nil).AllowMultipleAllocations(true).Obj(),
			},
			request: testingdra.MakeDeviceRequest("gpu", "disjoint.example.com", 1).Obj(),
			wantErr: field.ErrorList{field.InternalError(reqPath, errors.New(`insufficient matching devices for capacity source "y" of driver "driver-a.example.com": no devices match`))},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			rct := utiltesting.MakeResourceClaimTemplate("pixel", "default").DeviceRequests(tc.request).Obj()
			cl := utiltesting.NewClientBuilder().
				WithIndex(&resourcev1.ResourceSlice{}, "spec.driver", func(obj client.Object) []string {
					return []string{obj.(*resourcev1.ResourceSlice).Spec.Driver}
				}).
				WithObjects(append([]client.Object{
					testingdra.MakeDeviceClass("a.example.com").CELSelector(`device.driver == "driver-a.example.com"`).Obj(),
					testingdra.MakeDeviceClass("both.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("single.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("xy.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("partial.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("partial-shared.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("shared.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("y-on-a.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("y-on-b.example.com").CELSelector("true").Obj(),
					testingdra.MakeDeviceClass("disjoint.example.com").CELSelector("true").Obj(),
					rct,
				}, tc.slices...)...).
				Build()
			wl := utiltestingapi.MakeWorkload("wl", "default").Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "pixel", ResourceClaimTemplateName: new("pixel")},
			}

			got, errs := DetermineCapacityResourcesForWorkload(ctx, cl, NewResourceSliceCache(cl), mapper, wl)
			if diff := cmp.Diff(tc.wantErr, errs, cmpopts.IgnoreFields(field.Error{}, "BadValue")); diff != "" {
				t.Errorf("errors (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("charges (-want +got):\n%s", diff)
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
