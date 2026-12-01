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
	"encoding/json"
	"maps"
	"math"
	"testing"

	"github.com/google/go-cmp/cmp"
	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// decimalFromNano returns the Decimal for v base units.
func decimalFromNano(v int64) Decimal { return Decimal{nano: NewAmount(v)} }

// bigDecimal returns the Decimal for s base units, for values past int64.
func bigDecimal(t *testing.T, s string) Decimal {
	t.Helper()
	return Decimal{nano: bigAmount(t, s)}
}

// The decay factor AdmissionFairSharing derives from a 168h half-life sampled
// every 5 minutes; small enough that a whole-milli result rounds to zero.
const longHalfLifeDecayFactor = 0.00034376390587387284

// The first cases are the ones #13621 added for the ResourceList implementation
// this replaced, so the digits the ledger has always produced stay pinned. The
// rest cover how many decimal places the factor has, which decides the power of
// ten the exact product is divided by, and values outside int64.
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
		"factor with 32 decimal places, the most a float64 below one has": {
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
			got := FromResourceList(tc.rl).MulFloatRoundDown(tc.f)
			if diff := cmp.Diff(tc.want, got.AsResourceList()); diff != "" {
				t.Errorf("MulFloatRoundDown() (-want,+got):\n%s", diff)
			}
		})
	}
}

// The message is part of what is checked: a missed check would panic too, on a
// nil mantissa, which a bare recover cannot tell apart.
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
			decimalFromNano(1).MulFloatRoundDown(tc)
		})
	}
}

// The value MulFloatRoundDown settles on when a LocalQueue goes idle, ported
// from #13621: rounding up would settle on a non-zero fixed point and leave
// usage that never expires.
func TestMulFloatRoundDownDecaysToZero(t *testing.T) {
	cases := map[string]float64{
		"168h half-life": 1 - longHalfLifeDecayFactor,
		"1h half-life":   0.94387431268169349,
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := decimalFromNano(2 * nanoPerUnit)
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

func TestDecimalEqualAndIsZero(t *testing.T) {
	cases := map[string]struct {
		a, b       Decimal
		wantEqual  bool
		wantIsZero bool
	}{
		"zero":                        {a: Decimal{}, b: decimalFromNano(0), wantEqual: true, wantIsZero: true},
		"different small values":      {a: decimalFromNano(1), b: decimalFromNano(2), wantEqual: false, wantIsZero: false},
		"past int64 against small":    {a: bigDecimal(t, "18446744073709551616"), b: decimalFromNano(math.MaxInt64), wantEqual: false, wantIsZero: false},
		"equal values past int64":     {a: bigDecimal(t, "18446744073709551616"), b: bigDecimal(t, "18446744073709551616"), wantEqual: true, wantIsZero: false},
		"different values past int64": {a: bigDecimal(t, "18446744073709551616"), b: bigDecimal(t, "36893488147419103232"), wantEqual: false, wantIsZero: false},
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

// CalculateUsage turns each Decimal into a float64 for the fair-sharing score.
// Quantity.AsApproximateFloat64 depends on how the Quantity is stored, and the
// ledger has always held decayed and penalized values as an inf.Dec at scale 9,
// so the score must be what that form gives.
func TestDecimalAsApproximateFloat64(t *testing.T) {
	cases := map[string]struct {
		in   Decimal
		want float64
	}{
		"decayed CPU":    {in: decimalFromNano(687527), want: 0.0006875270000000001},
		"decayed memory": {in: bigDecimal(t, "17173963365066905508"), want: 1.7173963365066906e+10},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, tc.in.AsApproximateFloat64()); diff != "" {
				t.Errorf("AsApproximateFloat64() (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestDecimalString(t *testing.T) {
	cases := map[string]struct {
		in   Decimal
		want string
	}{
		"zero":               {in: Decimal{}, want: "0"},
		"one base unit":      {in: decimalFromNano(1), want: "1n"},
		"milli":              {in: decimalFromNano(1_500_000_000), want: "1500m"},
		"negative":           {in: decimalFromNano(-2_500_000_000), want: "-2500m"},
		"a value past int64": {in: bigDecimal(t, "18446744073709551616"), want: "18446744073709551616n"},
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
func TestResourcesJSONRoundTrip(t *testing.T) {
	cases := map[string]struct {
		in       Decimal
		wantJSON string
	}{
		"100E":           {in: bigDecimal(t, "100000000000000000000000000000"), wantJSON: `"100E"`},
		"10^21":          {in: bigDecimal(t, "1000000000000000000000000000000"), wantJSON: `"1e21"`},
		"10^24":          {in: bigDecimal(t, "1000000000000000000000000000000000"), wantJSON: `"1e24"`},
		"negative 10^21": {in: bigDecimal(t, "-1000000000000000000000000000000"), wantJSON: `"-1e21"`},
		"10^21 + 1n":     {in: bigDecimal(t, "1000000000000000000000000000001"), wantJSON: `"1000000000000000000000000000001n"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(Resources{corev1.ResourceMemory: tc.in}.AsResourceList())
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
			if diff := cmp.Diff(Resources{corev1.ResourceMemory: tc.in}, FromResourceList(rl)); diff != "" {
				t.Errorf("read back (-want,+got):\n%s", diff)
			}
		})
	}
}

// A Quantity built in code can still be finer than the ledger's scale. Those
// digits are dropped towards zero, as inf.RoundDown would.
func TestFromResourceListDropsDigitsPastScale(t *testing.T) {
	cases := map[string]struct {
		unscaled int64
		scale    int32
		want     Decimal
	}{
		"0.000001234567 to 1234n": {unscaled: 1234567, scale: 12, want: decimalFromNano(1234)},
		"towards zero, not down":  {unscaled: -1234567, scale: 12, want: decimalFromNano(-1234)},
		"0.0000000005 to 0n":      {unscaled: 5, scale: 10, want: decimalFromNano(0)},
		"already at the scale":    {unscaled: 1031291, scale: 9, want: decimalFromNano(1031291)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			q := resource.NewDecimalQuantity(*inf.NewDec(tc.unscaled, inf.Scale(tc.scale)), resource.DecimalSI)
			got := FromResourceList(corev1.ResourceList{corev1.ResourceMemory: *q})
			if diff := cmp.Diff(Resources{corev1.ResourceMemory: tc.want}, got); diff != "" {
				t.Errorf("FromResourceList(%s) (-want,+got):\n%s", q.AsDec(), diff)
			}
		})
	}
}

// A zero keeps whatever exponent it was written with, which must not be aligned
// to the scale: 10^10000009 takes seconds to build. The result would still be
// zero, so what is checked is that nothing is allocated beyond what a plain 0
// costs.
func TestFromResourceListZeroWithLargeExponent(t *testing.T) {
	plainZero := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}
	wantAllocs := testing.AllocsPerRun(1, func() { FromResourceList(plainZero) })
	cases := map[string]string{
		"positive exponent": "0e10000000",
		"negative zero":     "-0e10000000",
		"negative exponent": "0e-10000000",
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(tc)}
			var got Resources
			if allocs := testing.AllocsPerRun(1, func() { got = FromResourceList(rl) }); allocs != wantAllocs {
				t.Errorf("FromResourceList(%s) allocated %v times, want %v as for 0", tc, allocs, wantAllocs)
			}
			if diff := cmp.Diff(Resources{corev1.ResourceCPU: {}}, got); diff != "" {
				t.Errorf("FromResourceList(%s) (-want,+got):\n%s", tc, diff)
			}
		})
	}
}

// A Decimal built from a Quantity must not alias that Quantity. Only this
// shape can: the scale has to be exactly 9, so the conversion copies instead of
// computing a fresh big.Int, and the value has to be past int64, so
// decimalFromBig keeps it by pointer. Roughly 16Gi of memory with a nano tail,
// which is the shape a ledger value takes.
func TestFromResourceListDoesNotAlias(t *testing.T) {
	rl := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("17179869184.000000001")}
	got := FromResourceList(rl)
	q := rl[corev1.ResourceMemory]
	q.Add(resource.MustParse("1000"))
	if diff := cmp.Diff(Resources{corev1.ResourceMemory: bigDecimal(t, "17179869184000000001")}, got); diff != "" {
		t.Errorf("mutating the Quantity changed the Decimal (-want,+got):\n%s", diff)
	}
}

// nil and empty must survive the round trip, as they did on the ResourceList
// the ledger held before.
func TestResourcesConversion(t *testing.T) {
	cases := map[string]struct {
		rl   corev1.ResourceList
		want Resources
	}{
		"nil": {rl: nil, want: nil},
		"empty": {
			rl:   corev1.ResourceList{},
			want: Resources{},
		},
		"several resources": {
			rl: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
				"nvidia.com/gpu":      resource.MustParse("343763n"),
			},
			want: Resources{
				corev1.ResourceCPU:    decimalFromNano(500_000_000),
				corev1.ResourceMemory: bigDecimal(t, "17179869184000000000"),
				"nvidia.com/gpu":      decimalFromNano(343763),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, FromResourceList(tc.rl)); diff != "" {
				t.Errorf("FromResourceList() (-want,+got):\n%s", diff)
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

// CPU is accounted in milli and everything else in whole units, so the two
// convert by different factors.
func TestResourcesFromAccountedAmounts(t *testing.T) {
	cases := map[string]struct {
		requests Requests
		flavors  FlavorResourceQuantities
		want     Resources
	}{
		"empty": {
			requests: NewRequests(),
			flavors:  nil,
			want:     nil,
		},
		"CPU in milli, others in whole units": {
			requests: NewRequestsFromMap(map[corev1.ResourceName]int64{
				corev1.ResourceCPU:    1500,
				corev1.ResourceMemory: 17179869184,
				"nvidia.com/gpu":      2,
			}),
			flavors: FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}:    NewAmount(1500),
				{Flavor: "default", Resource: corev1.ResourceMemory}: NewAmount(17179869184),
				{Flavor: "default", Resource: "nvidia.com/gpu"}:      NewAmount(2),
			},
			want: Resources{
				corev1.ResourceCPU:    decimalFromNano(1_500_000_000),
				corev1.ResourceMemory: bigDecimal(t, "17179869184000000000"),
				"nvidia.com/gpu":      decimalFromNano(2_000_000_000),
			},
		},
		"flavors of one resource are summed": {
			requests: NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1500}),
			flavors: FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: corev1.ResourceCPU}: NewAmount(1000),
				{Flavor: "spot", Resource: corev1.ResourceCPU}:      NewAmount(500),
			},
			want: Resources{corev1.ResourceCPU: decimalFromNano(1_500_000_000)},
		},
		"a total past int64 is not capped": {
			requests: func() Requests {
				r := NewRequestsFromMap(map[corev1.ResourceName]int64{"example.com/units": math.MaxInt64})
				r.Add(NewRequestsFromMap(map[corev1.ResourceName]int64{"example.com/units": 1}))
				return r
			}(),
			flavors: FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: "example.com/units"}: NewAmount(math.MaxInt64),
				{Flavor: "spot", Resource: "example.com/units"}:      NewAmount(1),
			},
			want: Resources{"example.com/units": bigDecimal(t, "9223372036854775808000000000")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, ResourcesFromRequests(tc.requests)); diff != "" {
				t.Errorf("ResourcesFromRequests() (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, tc.flavors.ToResources()); diff != "" {
				t.Errorf("ToResources() (-want,+got):\n%s", diff)
			}
		})
	}
}

// Add and Sub are called on maps the ledger shares with readers, so they must
// not change either operand.
func TestResourcesAddAndSub(t *testing.T) {
	cases := map[string]struct {
		a, b    Resources
		wantAdd Resources
		wantSub Resources
	}{
		"nil and nil": {
			a: nil, b: nil,
			wantAdd: nil,
			wantSub: Resources{},
		},
		"nil and some": {
			a: nil, b: Resources{corev1.ResourceCPU: decimalFromNano(3)},
			wantAdd: Resources{corev1.ResourceCPU: decimalFromNano(3)},
			wantSub: Resources{corev1.ResourceCPU: decimalFromNano(-3)},
		},
		"overlapping and disjoint resources": {
			a: Resources{corev1.ResourceCPU: decimalFromNano(5), corev1.ResourceMemory: decimalFromNano(7)},
			b: Resources{corev1.ResourceCPU: decimalFromNano(5), "nvidia.com/gpu": decimalFromNano(1)},
			wantAdd: Resources{
				corev1.ResourceCPU:    decimalFromNano(10),
				corev1.ResourceMemory: decimalFromNano(7),
				"nvidia.com/gpu":      decimalFromNano(1),
			},
			wantSub: Resources{
				corev1.ResourceCPU:    decimalFromNano(0),
				corev1.ResourceMemory: decimalFromNano(7),
				"nvidia.com/gpu":      decimalFromNano(-1),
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
