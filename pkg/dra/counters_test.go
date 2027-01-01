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
	"maps"
	"math"
	stdslices "slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	ctrl "sigs.k8s.io/controller-runtime"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
)

func makeDevice(name string, profile string, memoryValue string) resourcev1.Device {
	dev := resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"gpu.nvidia.com/profile": {StringValue: &profile},
		},
	}
	if memoryValue != "" {
		dev.ConsumesCounters = []resourcev1.DeviceCounterConsumption{
			{
				CounterSet: "gpu-counter-set",
				Counters: map[string]resourcev1.Counter{
					"memory": {Value: resource.MustParse(memoryValue)},
				},
			},
		}
	}
	return dev
}

func makeCounterTestSlices(driver string, devices []resourcev1.Device) []resourcev1.ResourceSlice {
	shared := make(map[string]map[string]resourcev1.Counter)
	for i := range devices {
		for _, cc := range devices[i].ConsumesCounters {
			if shared[cc.CounterSet] == nil {
				shared[cc.CounterSet] = make(map[string]resourcev1.Counter)
			}
			maps.Copy(shared[cc.CounterSet], cc.Counters)
		}
	}
	csSlice := testingdra.MakeResourceSlice("counters", driver).NodeName("node").Pool("node", 1, 2).Obj()
	for name, counters := range shared {
		csSlice.Spec.SharedCounters = append(csSlice.Spec.SharedCounters, resourcev1.CounterSet{
			Name:     name,
			Counters: counters,
		})
	}
	devSlice := testingdra.MakeResourceSlice("devices", driver).NodeName("node").Pool("node", 1, 2).Obj()
	devSlice.Spec.Devices = devices
	return []resourcev1.ResourceSlice{*csSlice, *devSlice}
}

func makeDeviceWithMultipleCounters(name string, profile string, memory string, multiprocessors string) resourcev1.Device {
	dev := makeDevice(name, profile, memory)
	dev.ConsumesCounters[0].Counters["multiprocessors"] = resourcev1.Counter{Value: resource.MustParse(multiprocessors)}
	return dev
}

func TestComputeCounterCharges(t *testing.T) {
	defaultCC := &deviceClassCounterConfig{
		driver:      "gpu.nvidia.com",
		counterName: "memory",
	}

	tests := map[string]struct {
		cc            *deviceClassCounterConfig
		quotaResource corev1.ResourceName
		matched       []resourcev1.Device
		count         int64
		want          corev1.ResourceList
	}{
		"single device, count=1": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("mig-1g10gb-0", "1g.10gb", "9856Mi"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": resource.MustParse("9856Mi"),
			},
		},
		"single device, count=3": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("mig-1g10gb-0", "1g.10gb", "9856Mi"),
			},
			count: 3,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(9856*1024*1024*3, resource.BinarySI),
			},
		},
		"multiple devices same value, MAX is same": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("mig-1g10gb-0", "1g.10gb", "9856Mi"),
				makeDevice("mig-1g10gb-1", "1g.10gb", "9856Mi"),
				makeDevice("mig-1g10gb-2", "1g.10gb", "9856Mi"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": resource.MustParse("9856Mi"),
			},
		},
		"multiple devices different values, MAX wins": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("mig-1g10gb-0", "1g.10gb", "9856Mi"),
				makeDevice("mig-3g40gb-0", "3g.40gb", "40Gi"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": resource.MustParse("40Gi"),
			},
		},
		"counter not in config, skipped": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDeviceWithMultipleCounters("mig-1g10gb-0", "1g.10gb", "9856Mi", "14"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": resource.MustParse("9856Mi"),
			},
		},
		"multiple ConsumesCounters entries, MAX across counter sets": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				{
					Name: "multi-set-device",
					ConsumesCounters: []resourcev1.DeviceCounterConsumption{
						{
							CounterSet: "set-a",
							Counters: map[string]resourcev1.Counter{
								"memory": {Value: resource.MustParse("10Gi")},
							},
						},
						{
							CounterSet: "set-b",
							Counters: map[string]resourcev1.Counter{
								"memory": {Value: resource.MustParse("30Gi")},
							},
						},
					},
				},
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": resource.MustParse("30Gi"),
			},
		},
		"no consumesCounters, no deviceSelector": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("whole-gpu-0", "", ""),
			},
			count: 1,
			want:  nil,
		},
		"count multiplication saturates instead of overflowing int64": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("big-counter-0", "big", "8000000000000000000"),
			},
			count: 2,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(math.MaxInt64, resource.DecimalSI),
			},
		},
		// 1e19 > MaxInt64; Value() truncates it to 0, so without SafeValue
		// this device would silently charge nothing.
		"counter that Value() would truncate is clamped before multiply": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("truncating-0", "big", "10000000000000000000"),
			},
			count: 2,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(math.MaxInt64, resource.DecimalSI),
			},
		},
		"counter above int64 is clamped at count=1": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("overmax-0", "big", "9223372036854775808"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(math.MaxInt64, resource.DecimalSI),
			},
		},
		"negative counter is clamped to zero": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("negative-0", "big", "-5"),
			},
			count: 2,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(0, resource.DecimalSI),
			},
		},
		// count == 1 charges the counter value through Value(), which rounds a
		// fractional quantity up away from zero. This is conservative and
		// consistent with the count > 1 path; pin it so it cannot silently change.
		"fractional counter rounds up at count=1": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("fractional-0", "small", "500m"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(1, resource.DecimalSI),
			},
		},
		"negative counter is clamped to zero at count=1": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("negative-count1-0", "big", "-5"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(0, resource.DecimalSI),
			},
		},
		// A fractional negative like -500m (Value() -1, Sign() -1) is clamped to
		// 0 like any other negative; pin that it charges 0.
		"sub-integer negative counter is clamped to zero": {
			cc:            defaultCC,
			quotaResource: "gpu.memory",
			matched: []resourcev1.Device{
				makeDevice("negative-fractional-0", "small", "-500m"),
			},
			count: 1,
			want: corev1.ResourceList{
				"gpu.memory": *resource.NewQuantity(0, resource.DecimalSI),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			devices := make([]resourcev1.Device, 0, max(len(tc.matched), int(tc.count)))
			devices = append(devices, tc.matched...)
			for i := len(devices); i < int(tc.count); i++ {
				extra := *tc.matched[0].DeepCopy()
				extra.Name = fmt.Sprintf("%s-%d", tc.matched[0].Name, i)
				devices = append(devices, extra)
			}
			cache := NewResourceSliceCache(nil)
			cache.cachedSlices[tc.cc.driver] = makeCounterTestSlices(string(tc.cc.driver), devices)

			reqPath := field.NewPath("spec", "podSets").Index(0).
				Child("template", "spec", "resourceClaims").Index(0).
				Child("devices", "requests").Index(0)
			source := deviceClassCounterConfig{
				quotaResource:  tc.quotaResource,
				driver:         tc.cc.driver,
				counterName:    tc.cc.counterName,
				deviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
			}
			got, errs := processCounterCharge(ctx, cache, []deviceClassCounterConfig{source}, nil, nil, tc.count, reqPath)
			if tc.want == nil {
				if len(errs) != 1 || errs[0].Type != field.ErrorTypeInternal || !strings.Contains(errs[0].Detail, "no consumesCounters entry") {
					t.Fatalf("expected missing consumesCounters InternalError, got %v", errs)
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("processCounterCharge() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestComputeCounterChargesLogsNegativeCounter pins that a negative driver
// counter is not only clamped to zero but also surfaced through the logger, so
// a misbehaving driver leaves an operator-visible trace instead of a silent
// clamp.
func TestComputeCounterChargesLogsNegativeCounter(t *testing.T) {
	// Verbosity 1 together with the "level"=1 check below pins that the clamp is
	// logged at V(1) as a controller-local anomaly with a safe fallback, visible
	// when anomaly/lifecycle logs are enabled.
	var logged []string
	logger := funcr.New(
		func(_, args string) { logged = append(logged, args) },
		funcr.Options{Verbosity: 1},
	)
	ctx := ctrl.LoggerInto(t.Context(), logger)
	cache := NewResourceSliceCache(nil)
	cache.cachedSlices["gpu.nvidia.com"] = makeCounterTestSlices("gpu.nvidia.com", []resourcev1.Device{
		makeDevice("negative-0", "big", "-5"),
	})

	reqPath := field.NewPath("spec", "podSets").Index(0).
		Child("template", "spec", "resourceClaims").Index(0).
		Child("devices", "requests").Index(0)
	source := deviceClassCounterConfig{
		quotaResource:  "gpu.memory",
		driver:         "gpu.nvidia.com",
		counterName:    "memory",
		deviceSelector: resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}},
	}
	got, errs := processCounterCharge(ctx, cache, []deviceClassCounterConfig{source}, nil, nil, 1, reqPath)
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}

	want := corev1.ResourceList{
		"gpu.memory": *resource.NewQuantity(0, resource.DecimalSI),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("processCounterCharge() mismatch (-want +got):\n%s", diff)
	}

	if len(logged) == 0 {
		t.Fatalf("expected a V(1) log line for the negative counter, got none")
	}
	joined := strings.Join(logged, "\n")
	for _, substr := range []string{`"level"=1`, "Unexpected negative device value from driver, clamping to 0", "gpu.nvidia.com", "memory", "-5"} {
		if !strings.Contains(joined, substr) {
			t.Errorf("expected log output to contain %q, got:\n%s", substr, joined)
		}
	}
}

func TestSelectorErrorPaths(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewClientBuilder().WithObjects(testingdra.MakeDeviceClass("valid-device-class").Obj()).Build()
	claimPath := field.NewPath("spec", "podSets").Index(0).Child("template", "spec", "resourceClaims").Index(0)
	reqPath := claimPath.Child("devices", "requests").Index(1)

	cache := dracel.NewCache(1, dracel.Features{})
	validSelector := cache.GetOrCompile("device.driver == 'gpu.example.com'")
	if validSelector.Error != nil {
		t.Fatalf("CEL compilation failed: %v", validSelector.Error)
	}

	slices := []*resourcev1.ResourceSlice{
		testingdra.MakeResourceSlice("slice-1", "gpu.example.com").
			Pool("pool1", 1, 1).
			Device("gpu-0").
			Obj(),
	}
	// An attribute without a value makes the CEL evaluation fail.
	slices[0].Spec.Devices[0].Attributes["gpu.example.com/type"] = resourcev1.DeviceAttribute{}

	tests := map[string]struct {
		run        func() field.ErrorList
		wantField  string
		wantDetail string
	}{
		"DeviceClass lookup error": {
			run: func() field.ErrorList {
				_, _, errs := prepareDeviceSelectors(ctx, cl, "missing-device-class", nil, make(map[string]*resourcev1.DeviceClass), claimPath, 1)
				return errs
			},
			wantField: reqPath.String(),
		},
		"request selector compilation error": {
			run: func() field.ErrorList {
				_, _, errs := prepareDeviceSelectors(
					ctx,
					cl,
					"valid-device-class",
					[]resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: "device.driver =="}}},
					make(map[string]*resourcev1.DeviceClass),
					claimPath,
					1,
				)
				return errs
			},
			wantField: reqPath.Child("exactly", "selectors").Index(0).Child("cel", "expression").String(),
		},
		"request selector evaluation error": {
			run: func() field.ErrorList {
				_, errs := matchDevicesWithSelectors(ctx, slices, []dracel.CompilationResult{validSelector}, nil, nil, reqPath)
				return errs
			},
			wantField:  reqPath.String(),
			wantDetail: "unsupported attribute value",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			errs := tc.run()
			if len(errs) != 1 {
				t.Fatalf("expected one error, got %d: %v", len(errs), errs)
			}
			if errs[0].Field != tc.wantField {
				t.Errorf("field path = %q, want %q", errs[0].Field, tc.wantField)
			}
			if tc.wantDetail != "" && !strings.Contains(errs[0].Detail, tc.wantDetail) {
				t.Errorf("error detail = %q, want it to contain %q", errs[0].Detail, tc.wantDetail)
			}
		})
	}
}

func TestCounterChargeAcrossDrivers(t *testing.T) {
	const class = "gpu.example.com"
	type sourceSpec struct {
		quotaResource corev1.ResourceName
		counterName   string
		driver        string
		selector      string
	}
	type deviceSpec struct {
		driver   string
		pool     string
		name     string
		counters map[string]string
	}

	reqPath := field.NewPath("spec", "podSets").Index(0).
		Child("template", "spec", "resourceClaims").Index(0).
		Child("devices", "requests").Index(0)
	internalErr := field.ErrorList{field.InternalError(reqPath, errors.New(""))}

	sameNameSources := []sourceSpec{
		{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"},
		{quotaResource: "gpu-memory", counterName: "memory", driver: "b.example.com"},
	}
	diffNameSources := []sourceSpec{
		{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"},
		{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
	}
	equalSameDevices := []deviceSpec{
		{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
		{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
	}
	unequalSameDevices := []deviceSpec{
		{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
		{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "12"}},
	}
	equalDiffDevices := []deviceSpec{
		{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
		{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"hbm": "8"}},
	}
	unequalDiffDevices := []deviceSpec{
		{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
		{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"hbm": "12"}},
	}

	wl := utiltestingapi.MakeWorkload("wl", "ns").PodSets(*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "gpu").Obj()).Obj()
	for name, tc := range map[string]struct {
		sources          []sourceSpec
		devices          []deviceSpec
		selector         string
		count            int64
		want             map[kueue.PodSetReference]corev1.ResourceList
		wantErrs         field.ErrorList
		wantErrSubstring string
	}{
		"same counter, equal values, both drivers, count 1": {
			sources: sameNameSources, devices: equalSameDevices, selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"same counter, unequal values, both drivers, count 1": {
			sources: sameNameSources, devices: unequalSameDevices, selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"same counter, unequal values, both drivers, count 2": {
			sources: sameNameSources, devices: unequalSameDevices, selector: "true", count: 2,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("24")}},
		},
		"different counters, equal values, both drivers, count 1": {
			sources: diffNameSources, devices: equalDiffDevices, selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"different counters, unequal values, both drivers, count 1": {
			sources: diffNameSources, devices: unequalDiffDevices, selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"different counters, unequal values, both drivers, count 2": {
			sources: diffNameSources, devices: unequalDiffDevices, selector: "true", count: 2,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("24")}},
		},
		"different counters, only driver A eligible, count 1": {
			sources: diffNameSources, devices: unequalDiffDevices, selector: "device.driver == 'a.example.com'", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"different counters, only driver B eligible, count 1": {
			sources: diffNameSources, devices: unequalDiffDevices, selector: "device.driver == 'b.example.com'", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"different counters, count 3 exceeds combined devices": {
			sources: diffNameSources, devices: unequalDiffDevices, selector: "true", count: 3,
			wantErrs: internalErr, wantErrSubstring: "insufficient matching devices",
		},
		"different counters, reversed source order": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
				{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"},
			},
			devices: unequalDiffDevices, selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"single-driver mapping": {
			sources:  []sourceSpec{{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"}},
			devices:  equalSameDevices[:1],
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"multiple independent quota mappings": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
				{quotaResource: "gpu-compute", counterName: "cores", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8", "cores": "4"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"hbm": "12"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{
				"main": {
					"gpu-memory":  resource.MustParse("12"),
					"gpu-compute": resource.MustParse("4"),
				},
			},
		},
		"same driver, two additive counters sum (8+12=20)": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com", selector: "true"},
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "a.example.com", selector: "true"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8", "hbm": "12"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("20")}},
		},
		"same driver, two equal additive counters (4+4=8)": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"x": "4", "y": "4"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"same driver, two additive counters, two devices, count 2": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu-0", counters: map[string]string{"x": "4", "y": "4"}},
				{driver: "a.example.com", pool: "node", name: "gpu-1", counters: map[string]string{"x": "4", "y": "4"}},
			},
			selector: "true", count: 2,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("16")}},
		},
		"multiple drivers with multiple additive counters (max(4+4, 6+6)=12)": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "memory", driver: "b.example.com"},
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"x": "4", "y": "4"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "6", "hbm": "6"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"multiple drivers with multiple additive counters, reversed source order": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
				{quotaResource: "gpu-memory", counterName: "memory", driver: "b.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"x": "4", "y": "4"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "6", "hbm": "6"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"overlapping selectors on same driver do not double-count device for count 2": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com", selector: "true"},
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "a.example.com", selector: "true"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8", "hbm": "12"}},
			},
			selector: "true", count: 2,
			wantErrs: internalErr, wantErrSubstring: "insufficient matching devices",
		},
		"unrelated larger counter on device is ignored": {
			sources: diffNameSources,
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8", "hbm": "100"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "200", "hbm": "12"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("12")}},
		},
		"matched device lacks configured counter": {
			sources: diffNameSources,
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"other": "8"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"other": "12"}},
			},
			selector: "true", count: 1,
			wantErrs: internalErr, wantErrSubstring: "no consumesCounters entry",
		},
		"missing configured counter on second driver is not masked by first": {
			sources: diffNameSources,
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"other": "12"}},
			},
			selector: "true", count: 1,
			wantErrs: internalErr, wantErrSubstring: `no consumesCounters entry for counter "hbm"`,
		},
		"missing configured counter on first driver is not masked by second": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "hbm", driver: "b.example.com"},
				{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"other": "12"}},
			},
			selector: "true", count: 1,
			wantErrs: internalErr, wantErrSubstring: `no consumesCounters entry for counter "hbm"`,
		},
		"matching device with no consumesCounters on second driver is not masked": {
			sources: diffNameSources,
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
				{driver: "b.example.com", pool: "node", name: "gpu"},
			},
			selector: "true", count: 1,
			wantErrs: internalErr, wantErrSubstring: `no consumesCounters entry for counter "hbm"`,
		},
		"second driver with zero matching devices does not block first driver": {
			sources: diffNameSources,
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"memory": "8"}},
				{driver: "b.example.com", pool: "node", name: "gpu", counters: map[string]string{"other": "12"}},
			},
			selector: "device.driver == 'a.example.com'", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("8")}},
		},
		"same source, one valid device and one missing counter returns missing-counter error": {
			sources: []sourceSpec{{quotaResource: "gpu-memory", counterName: "hbm", driver: "a.example.com"}},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu-0", counters: map[string]string{"hbm": "12"}},
				{driver: "a.example.com", pool: "node", name: "gpu-1", counters: map[string]string{"other": "8"}},
			},
			selector: "true", count: 1,
			wantErrs: internalErr, wantErrSubstring: `no consumesCounters entry for counter "hbm"`,
		},
		"same driver, two pools with identical device names count independently": {
			sources: []sourceSpec{{quotaResource: "gpu-memory", counterName: "memory", driver: "a.example.com"}},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "pool-1", name: "gpu", counters: map[string]string{"memory": "8"}},
				{driver: "a.example.com", pool: "pool-2", name: "gpu", counters: map[string]string{"memory": "8"}},
			},
			selector: "true", count: 2,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("16")}},
		},
		"same driver, valid zero counter": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"x": "0", "y": "0"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": resource.MustParse("0")}},
		},
		"same driver, overflowing additive counters saturate at MaxInt64": {
			sources: []sourceSpec{
				{quotaResource: "gpu-memory", counterName: "x", driver: "a.example.com"},
				{quotaResource: "gpu-memory", counterName: "y", driver: "a.example.com"},
			},
			devices: []deviceSpec{
				{driver: "a.example.com", pool: "node", name: "gpu", counters: map[string]string{"x": "9223372036854775806", "y": "10"}},
			},
			selector: "true", count: 1,
			want: map[kueue.PodSetReference]corev1.ResourceList{"main": {"gpu-memory": *resource.NewQuantity(math.MaxInt64, resource.DecimalSI)}},
		},
		"zero matching devices across all sources": {
			sources:  diffNameSources,
			devices:  unequalDiffDevices,
			selector: "device.driver == 'c.example.com'", count: 1,
			wantErrs: internalErr, wantErrSubstring: "insufficient matching devices",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			mapper := NewResourceMapper()
			for _, s := range tc.sources {
				sel := s.selector
				if sel == "" {
					sel = "device.driver == '" + s.driver + "'"
				}
				mapper.deviceClassCounters[class] = append(mapper.deviceClassCounters[class], deviceClassCounterConfig{
					quotaResource: s.quotaResource,
					counterName:   s.counterName,
					driver:        DriverReference(s.driver),
					deviceSelector: resourcev1.DeviceSelector{
						CEL: &resourcev1.CELDeviceSelector{Expression: sel},
					},
				})
			}

			cl := utiltesting.NewClientBuilder().WithObjects(
				testingdra.MakeDeviceClass(class).CELSelector(tc.selector).Obj(),
				utiltesting.MakeResourceClaimTemplate("gpu", "ns").DeviceRequest("gpu", class, tc.count).Obj(),
			).Build()
			cache := NewResourceSliceCache(cl)
			type poolKey struct {
				driver string
				pool   string
			}
			poolSlices := make(map[poolKey]*struct {
				cs  *testingdra.ResourceSliceWrapper
				dev *resourcev1.ResourceSlice
			})
			for _, d := range tc.devices {
				pk := poolKey{driver: d.driver, pool: d.pool}
				entry, exists := poolSlices[pk]
				if !exists {
					entry = &struct {
						cs  *testingdra.ResourceSliceWrapper
						dev *resourcev1.ResourceSlice
					}{
						cs:  testingdra.MakeResourceSlice(fmt.Sprintf("%s-%s-counters", d.driver, d.pool), d.driver).NodeName("node").Pool(d.pool, 1, 2),
						dev: testingdra.MakeResourceSlice(fmt.Sprintf("%s-%s-devices", d.driver, d.pool), d.driver).NodeName("node").Pool(d.pool, 1, 2).Obj(),
					}
					poolSlices[pk] = entry
				}
				dev := resourcev1.Device{Name: d.name}
				counters := make(map[string]resourcev1.Counter, len(d.counters))
				cNames := make([]string, 0, len(d.counters))
				for cName := range d.counters {
					cNames = append(cNames, cName)
				}
				stdslices.Sort(cNames)
				for _, cName := range cNames {
					cVal := d.counters[cName]
					entry.cs = entry.cs.CounterSet("gpu", cName, cVal)
					counters[cName] = resourcev1.Counter{Value: resource.MustParse(cVal)}
				}
				if len(counters) > 0 {
					dev.ConsumesCounters = []resourcev1.DeviceCounterConsumption{
						{CounterSet: "gpu", Counters: counters},
					}
				}
				entry.dev.Spec.Devices = append(entry.dev.Spec.Devices, dev)
			}
			for pk, entry := range poolSlices {
				cache.cachedSlices[DriverReference(pk.driver)] = append(
					cache.cachedSlices[DriverReference(pk.driver)],
					*entry.cs.Obj(),
					*entry.dev,
				)
			}

			got, errs := GetCounterResourcesForWorkload(ctx, cl, cache, mapper, wl)
			if diff := cmp.Diff(tc.wantErrs, errs, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Fatalf("unexpected errors (-want/+got):\n%s\nactual errs: %v", diff, errs)
			}
			if tc.wantErrSubstring != "" && (len(errs) == 0 || !strings.Contains(errs[0].Detail, tc.wantErrSubstring)) {
				t.Fatalf("expected error detail to contain %q, got %v", tc.wantErrSubstring, errs)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unexpected counter resources (-want/+got):\n%s", diff)
			}
		})
	}
}
