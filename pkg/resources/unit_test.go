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

package resources

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestAccountingScale(t *testing.T) {
	const fractional = corev1.ResourceName("example.com/fractional-capacity")

	if got := AccountingScale(corev1.ResourceCPU); got != 3 {
		t.Errorf("AccountingScale(cpu) = %d, want 3", got)
	}
	if got := AccountingScale(corev1.ResourceMemory); got != 0 {
		t.Errorf("AccountingScale(memory) = %d, want 0", got)
	}
	if got := AccountingScale("example.com/gpu"); got != 0 {
		t.Errorf("AccountingScale(unregistered) = %d, want 0", got)
	}
	if got := AccountingScale(fractional); got != 0 {
		t.Errorf("AccountingScale(fractional before registration) = %d, want 0", got)
	}

	SetDRACapacityResources(fractional)
	defer SetDRACapacityResources()
	if got := AccountingScale(fractional); got != 3 {
		t.Errorf("AccountingScale(fractional after registration) = %d, want 3", got)
	}
}

func TestMilliAccountedConversions(t *testing.T) {
	const fractional = corev1.ResourceName("example.com/fractional-capacity")
	SetDRACapacityResources(fractional)
	defer SetDRACapacityResources()

	formatter := NewResourceFormatter()

	// The scale follows the resource, not the spelling of the value: 250m
	// and 1 are held on the same milli scale.
	if got := AmountFromQuantity(fractional, resource.MustParse("250m")); !got.Equal(NewAmount(250)) {
		t.Errorf("AmountFromQuantity(250m) = %s, want 250", got)
	}
	if got := AmountFromQuantity(fractional, resource.MustParse("1")); !got.Equal(NewAmount(1000)) {
		t.Errorf("AmountFromQuantity(1) = %s, want 1000", got)
	}
	if got := AmountFromQuantity(fractional, resource.MustParse("3501m")); !got.Equal(NewAmount(3501)) {
		t.Errorf("AmountFromQuantity(3501m) = %s, want 3501", got)
	}

	// The way back out renders milli amounts as milli quantities.
	if got := formatter.AmountQuantity(fractional, NewAmount(750)); got.String() != "750m" {
		t.Errorf("AmountQuantity(750) = %s, want 750m", got.String())
	}
	if got := formatter.AmountQuantity(fractional, NewAmount(1000)); got.String() != "1" {
		t.Errorf("AmountQuantity(1000) = %s, want 1", got.String())
	}
	if !formatter.HoldsAmount(fractional, NewAmount(750)) {
		t.Error("HoldsAmount(750) = false, want true")
	}

	// A whole-unit resource is untouched by the registration of another name.
	if got := AmountFromQuantity("example.com/gpu", resource.MustParse("7")); !got.Equal(NewAmount(7)) {
		t.Errorf("AmountFromQuantity(gpu 7) = %s, want 7", got)
	}
	if got := formatter.AmountQuantity("example.com/gpu", NewAmount(7)); got.String() != "7" {
		t.Errorf("AmountQuantity(gpu 7) = %s, want 7", got.String())
	}
}

func TestCapacityAccountingBoundaries(t *testing.T) {
	const name corev1.ResourceName = "example.com/capacity"
	SetDRACapacityResources(name, corev1.ResourceMemory, corev1.ResourcePods)
	defer SetDRACapacityResources()
	if AccountingScale(corev1.ResourceMemory) != 0 || AccountingScale(corev1.ResourcePods) != 0 {
		t.Fatal("native resource accounting units changed")
	}
	f := NewResourceFormatter()
	f.RegisterBinaryFormattedResource(name)
	for _, raw := range []string{"250m", "2Gi", "10P", "9223372036854775807"} {
		q := resource.MustParse(raw)
		amount := AmountFromQuantity(name, q)
		got := f.AmountQuantity(name, amount)
		if !got.Equal(q) || (raw == "2Gi" && got.String() != raw) {
			t.Errorf("round trip for %s = %s", raw, got.String())
		}
	}
	if got := AmountFromQuantity(name, resource.MustParse("10P")).AsApproximateFloat64(name); got != 1e16 {
		t.Errorf("metric for 10P = %g, want 1e16", got)
	}
}
