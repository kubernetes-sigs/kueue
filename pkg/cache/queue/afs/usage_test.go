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

package afs

import (
	"encoding/json"
	"maps"
	"math"
	"math/big"
	"testing"

	"github.com/google/go-cmp/cmp"
	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"sigs.k8s.io/kueue/pkg/resources"
)

func nanoAmountOf(v int64) nanoAmount { return nanoAmount{nano: resources.NewAmount(v)} }

func bigNanoAmount(t *testing.T, s string) nanoAmount {
	t.Helper()
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		t.Fatalf("SetString(%q) failed", s)
	}
	return nanoAmountFromBig(v)
}

// The decay factor for a 168h half-life sampled every 5m: small enough that a
// whole-milli result rounds to zero.
const longHalfLifeDecayFactor = 0.00034376390587387284

// The first cases are #13621's, pinning the ledger's digits. The rest vary the
// factor's decimal places, which set the power of ten the product is divided by.
func TestMulFloatRoundDown(t *testing.T) {
	cases := map[string]struct {
		rl   corev1.ResourceList
		f    float64
		want corev1.ResourceList
	}{
		"large quantity does not overflow": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Ti")},
			f:    longHalfLifeDecayFactor,
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("24190234349953124739n")},
		},
		"sub-milli results are preserved for every resource": {
			rl: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
				"nvidia.com/gpu":      resource.MustParse("1"),
			},
			f: longHalfLifeDecayFactor,
			want: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("687527n"),
				corev1.ResourceMemory: resource.MustParse("5905818933094024n"),
				"nvidia.com/gpu":      resource.MustParse("343763n"),
			},
		},
		"scaling by one is lossless": {
			rl:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
			f:    1,
			want: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
		},
		"scaling by zero": {
			rl:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			f:    0,
			want: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
		},
		"nil stays nil": {
			rl:   nil,
			f:    longHalfLifeDecayFactor,
			want: nil,
		},
		"empty stays empty": {
			rl:   corev1.ResourceList{},
			f:    longHalfLifeDecayFactor,
			want: corev1.ResourceList{},
		},
		"factor with one decimal place": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3n")},
			f:    0.5,
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1n")},
		},
		"negative values round towards zero": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("-3n")},
			f:    0.5,
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("-1n")},
		},
		"factor with 19 decimal places": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("9223372036854775807n")},
			f:    3e-19,
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2n")},
		},
		"factor 2^-53, 32 decimal places": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("340282366920938463463374607431768211456n")},
			f:    math.Ldexp(1, -53),
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("37778931862957160334023n")},
		},
		"smallest int64": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("-9223372036854775808n")},
			f:    1 - math.Ldexp(1, -53),
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("-9223372036854774885n")},
		},
		"largest int64 grows past int64": {
			rl:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("9223372036854775807n")},
			f:    2,
			want: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("18446744073709551614n")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := UsageFromResourceList(tc.rl).MulFloatRoundDown(tc.f)
			if diff := cmp.Diff(tc.want, got.AsResourceList()); diff != "" {
				t.Errorf("MulFloatRoundDown() (-want,+got):\n%s", diff)
			}
		})
	}
}

// Distinguishes the explicit rejection from a nil mantissa dereference.
func TestMulFloatRoundDownPanicsOnNonFinite(t *testing.T) {
	cases := map[string]float64{
		"NaN":  math.NaN(),
		"+Inf": math.Inf(1),
		"-Inf": math.Inf(-1),
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if diff := cmp.Diff("MulFloatRoundDown called with a non-finite factor: "+name, recover()); diff != "" {
					t.Errorf("MulFloatRoundDown(%v) panic (-want,+got):\n%s", tc, diff)
				}
			}()
			nanoAmountOf(1).MulFloatRoundDown(tc)
		})
	}
}

// Rounding must not leave usage that never expires (#13621).
func TestMulFloatRoundDownDecaysToZero(t *testing.T) {
	cases := map[string]float64{
		"168h half-life": 1 - longHalfLifeDecayFactor,
		"1h half-life":   0.94387431268169349,
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := nanoAmountOf(2 * nanoPerUnit)
			for range 200000 {
				d = d.MulFloatRoundDown(tc)
				if d.IsZero() {
					return
				}
			}
			t.Errorf("Unexpected residual usage, expecting decay to 0 got %s", d.String())
		})
	}
}

func TestNanoAmountEqualAndIsZero(t *testing.T) {
	cases := map[string]struct {
		a, b       nanoAmount
		wantEqual  bool
		wantIsZero bool
	}{
		"zero":                        {a: nanoAmount{}, b: nanoAmountOf(0), wantEqual: true, wantIsZero: true},
		"different small values":      {a: nanoAmountOf(1), b: nanoAmountOf(2), wantEqual: false, wantIsZero: false},
		"past int64 against small":    {a: bigNanoAmount(t, "18446744073709551616"), b: nanoAmountOf(math.MaxInt64), wantEqual: false, wantIsZero: false},
		"equal values past int64":     {a: bigNanoAmount(t, "18446744073709551616"), b: bigNanoAmount(t, "18446744073709551616"), wantEqual: true, wantIsZero: false},
		"different values past int64": {a: bigNanoAmount(t, "18446744073709551616"), b: bigNanoAmount(t, "36893488147419103232"), wantEqual: false, wantIsZero: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.a.Equal(tc.b); got != tc.wantEqual {
				t.Errorf("Equal() = %v, want %v", got, tc.wantEqual)
			}
			if got := tc.a.IsZero(); got != tc.wantIsZero {
				t.Errorf("IsZero() = %v, want %v", got, tc.wantIsZero)
			}
		})
	}
}

// Pins the existing fair-sharing score conversion.
func TestNanoAmountAsApproximateFloat64(t *testing.T) {
	cases := map[string]struct {
		in   nanoAmount
		want float64
	}{
		"decayed CPU":    {in: nanoAmountOf(687527), want: 0.0006875270000000001},
		"decayed memory": {in: bigNanoAmount(t, "17173963365066905508"), want: 1.7173963365066906e+10},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, tc.in.AsApproximateFloat64()); diff != "" {
				t.Errorf("AsApproximateFloat64() (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNanoAmountString(t *testing.T) {
	cases := map[string]struct {
		in   nanoAmount
		want string
	}{
		"zero":               {in: nanoAmount{}, want: "0"},
		"one base unit":      {in: nanoAmountOf(1), want: "1n"},
		"milli":              {in: nanoAmountOf(1_500_000_000), want: "1500m"},
		"negative":           {in: nanoAmountOf(-2_500_000_000), want: "-2500m"},
		"a value past int64": {in: bigNanoAmount(t, "18446744073709551616"), want: "18446744073709551616n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, tc.in.String()); diff != "" {
				t.Errorf("String() (-want,+got):\n%s", diff)
			}
		})
	}
}

// Restart recovery relies on lossless status serialization.
func TestUsageJSONRoundTrip(t *testing.T) {
	cases := map[string]struct {
		in       nanoAmount
		wantJSON string
	}{
		"100E":           {in: bigNanoAmount(t, "100000000000000000000000000000"), wantJSON: `"100E"`},
		"10^21":          {in: bigNanoAmount(t, "1000000000000000000000000000000"), wantJSON: `"1e21"`},
		"10^24":          {in: bigNanoAmount(t, "1000000000000000000000000000000000"), wantJSON: `"1e24"`},
		"negative 10^21": {in: bigNanoAmount(t, "-1000000000000000000000000000000"), wantJSON: `"-1e21"`},
		"10^21 + 1n":     {in: bigNanoAmount(t, "1000000000000000000000000000001"), wantJSON: `"1000000000000000000000000000001n"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(Usage{corev1.ResourceMemory: tc.in}.AsResourceList())
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if diff := cmp.Diff(`{"memory":`+tc.wantJSON+`}`, string(raw)); diff != "" {
				t.Errorf("JSON (-want,+got):\n%s", diff)
			}
			var rl corev1.ResourceList
			if err := json.Unmarshal(raw, &rl); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if diff := cmp.Diff(Usage{corev1.ResourceMemory: tc.in}, UsageFromResourceList(rl)); diff != "" {
				t.Errorf("read back (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestUsageFromResourceListDropsDigitsPastScale(t *testing.T) {
	cases := map[string]struct {
		unscaled int64
		scale    int32
		want     nanoAmount
	}{
		"0.000001234567 to 1234n": {unscaled: 1234567, scale: 12, want: nanoAmountOf(1234)},
		"towards zero, not down":  {unscaled: -1234567, scale: 12, want: nanoAmountOf(-1234)},
		"0.0000000005 to 0n":      {unscaled: 5, scale: 10, want: nanoAmountOf(0)},
		"already at the scale":    {unscaled: 1031291, scale: 9, want: nanoAmountOf(1031291)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			q := resource.NewDecimalQuantity(*inf.NewDec(tc.unscaled, inf.Scale(tc.scale)), resource.DecimalSI)
			got := UsageFromResourceList(corev1.ResourceList{corev1.ResourceMemory: *q})
			if diff := cmp.Diff(Usage{corev1.ResourceMemory: tc.want}, got); diff != "" {
				t.Errorf("UsageFromResourceList(%s) (-want,+got):\n%s", q.AsDec(), diff)
			}
		})
	}
}

// Converting a zero must not allocate based on its exponent.
func TestUsageFromResourceListZeroWithLargeExponent(t *testing.T) {
	plainZero := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}
	wantAllocs := testing.AllocsPerRun(1, func() { UsageFromResourceList(plainZero) })
	cases := map[string]string{
		"positive exponent": "0e10000000",
		"negative zero":     "-0e10000000",
		"negative exponent": "0e-10000000",
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(tc)}
			var got Usage
			if allocs := testing.AllocsPerRun(1, func() { got = UsageFromResourceList(rl) }); allocs != wantAllocs {
				t.Errorf("UsageFromResourceList(%s) allocated %v times, want %v as for 0", tc, allocs, wantAllocs)
			}
			if diff := cmp.Diff(Usage{corev1.ResourceCPU: {}}, got); diff != "" {
				t.Errorf("UsageFromResourceList(%s) (-want,+got):\n%s", tc, diff)
			}
		})
	}
}

// Only a scale-9 value past int64 reaches the path where the big.Int could be
// shared.
func TestUsageFromResourceListDoesNotAlias(t *testing.T) {
	rl := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("17179869184.000000001")}
	got := UsageFromResourceList(rl)
	q := rl[corev1.ResourceMemory]
	q.Add(resource.MustParse("1000"))
	if diff := cmp.Diff(Usage{corev1.ResourceMemory: bigNanoAmount(t, "17179869184000000001")}, got); diff != "" {
		t.Errorf("mutating the Quantity changed the nanoAmount (-want,+got):\n%s", diff)
	}
}

// nil and empty must stay distinct.
func TestUsageConversion(t *testing.T) {
	cases := map[string]struct {
		rl   corev1.ResourceList
		want Usage
	}{
		"nil": {rl: nil, want: nil},
		"empty": {
			rl:   corev1.ResourceList{},
			want: Usage{},
		},
		"several resources": {
			rl: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
				"nvidia.com/gpu":      resource.MustParse("343763n"),
			},
			want: Usage{
				corev1.ResourceCPU:    nanoAmountOf(500_000_000),
				corev1.ResourceMemory: bigNanoAmount(t, "17179869184000000000"),
				"nvidia.com/gpu":      nanoAmountOf(343763),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, UsageFromResourceList(tc.rl)); diff != "" {
				t.Errorf("UsageFromResourceList() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.rl, tc.want.AsResourceList()); diff != "" {
				t.Errorf("AsResourceList() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.rl, tc.want.MarshalLog()); diff != "" {
				t.Errorf("MarshalLog() (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestUsageFromAccountedAmounts(t *testing.T) {
	cases := map[string]struct {
		requests resources.Requests
		flavors  resources.FlavorResourceQuantities
		want     Usage
	}{
		"empty": {
			requests: resources.NewRequests(),
			flavors:  nil,
			want:     nil,
		},
		"CPU in milli, others in whole units": {
			requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
				corev1.ResourceCPU:    1500,
				corev1.ResourceMemory: 17179869184,
				"nvidia.com/gpu":      2,
			}),
			flavors: resources.FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(1500),
				{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(17179869184),
				{Flavor: "default", Resource: "nvidia.com/gpu"}:      resources.NewAmount(2),
			},
			want: Usage{
				corev1.ResourceCPU:    nanoAmountOf(1_500_000_000),
				corev1.ResourceMemory: bigNanoAmount(t, "17179869184000000000"),
				"nvidia.com/gpu":      nanoAmountOf(2_000_000_000),
			},
		},
		"flavors of one resource are summed": {
			requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1500}),
			flavors: resources.FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
				{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(500),
			},
			want: Usage{corev1.ResourceCPU: nanoAmountOf(1_500_000_000)},
		},
		"a total past int64 is not capped": {
			requests: func() resources.Requests {
				r := resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"example.com/units": math.MaxInt64})
				r.Add(resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"example.com/units": 1}))
				return r
			}(),
			flavors: resources.FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: "example.com/units"}: resources.NewAmount(math.MaxInt64),
				{Flavor: "spot", Resource: "example.com/units"}:      resources.NewAmount(1),
			},
			want: Usage{"example.com/units": bigNanoAmount(t, "9223372036854775808000000000")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, UsageFromRequests(tc.requests)); diff != "" {
				t.Errorf("UsageFromRequests() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, UsageFromFlavorQuantities(tc.flavors)); diff != "" {
				t.Errorf("UsageFromFlavorQuantities() (-want,+got):\n%s", diff)
			}
		})
	}
}

// The ledger shares these maps with readers.
func TestUsageAddAndSub(t *testing.T) {
	cases := map[string]struct {
		a, b    Usage
		wantAdd Usage
		wantSub Usage
	}{
		"nil and nil": {
			a: nil, b: nil,
			wantAdd: nil,
			wantSub: Usage{},
		},
		"nil and some": {
			a: nil, b: Usage{corev1.ResourceCPU: nanoAmountOf(3)},
			wantAdd: Usage{corev1.ResourceCPU: nanoAmountOf(3)},
			wantSub: Usage{corev1.ResourceCPU: nanoAmountOf(-3)},
		},
		"overlapping and disjoint resources": {
			a: Usage{corev1.ResourceCPU: nanoAmountOf(5), corev1.ResourceMemory: nanoAmountOf(7)},
			b: Usage{corev1.ResourceCPU: nanoAmountOf(5), "nvidia.com/gpu": nanoAmountOf(1)},
			wantAdd: Usage{
				corev1.ResourceCPU:    nanoAmountOf(10),
				corev1.ResourceMemory: nanoAmountOf(7),
				"nvidia.com/gpu":      nanoAmountOf(1),
			},
			wantSub: Usage{
				corev1.ResourceCPU:    nanoAmountOf(0),
				corev1.ResourceMemory: nanoAmountOf(7),
				"nvidia.com/gpu":      nanoAmountOf(-1),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a, b := maps.Clone(tc.a), maps.Clone(tc.b)
			if diff := cmp.Diff(tc.wantAdd, tc.a.Add(tc.b)); diff != "" {
				t.Errorf("Add() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantSub, tc.a.Sub(tc.b)); diff != "" {
				t.Errorf("Sub() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(a, tc.a); diff != "" {
				t.Errorf("the receiver changed (-before,+after):\n%s", diff)
			}
			if diff := cmp.Diff(b, tc.b); diff != "" {
				t.Errorf("the argument changed (-before,+after):\n%s", diff)
			}
		})
	}
}

func TestUsageIsZero(t *testing.T) {
	cases := map[string]struct {
		u    Usage
		want bool
	}{
		"nil":                 {u: nil, want: true},
		"empty":               {u: Usage{}, want: true},
		"explicit zero":       {u: Usage{corev1.ResourceCPU: nanoAmountOf(0)}, want: true},
		"non-zero":            {u: Usage{corev1.ResourceCPU: nanoAmountOf(1)}, want: false},
		"mixed zero/non-zero": {u: Usage{corev1.ResourceCPU: nanoAmountOf(0), corev1.ResourceMemory: nanoAmountOf(5)}, want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.u.IsZero(); got != tc.want {
				t.Errorf("Usage.IsZero() = %t, want %t", got, tc.want)
			}
		})
	}
}
