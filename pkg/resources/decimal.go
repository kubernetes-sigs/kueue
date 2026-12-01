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
	"fmt"
	"maps"
	"math"
	"math/big"
	"strconv"
	"strings"

	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// scale is how many decimal places a Decimal keeps: the precision #13621 gave
// AdmissionFairSharing so that sub-milli contributions are kept, and the finest
// a Quantity carries.
const scale = 9

// nanoPerUnit is 10^scale: the base units in one unit the API reports.
const nanoPerUnit = 1_000_000_000

// baseUnitsPerAmountUnit is how many base units one unit of an Amount is: CPU
// is accounted in milli, everything else in the whole units the API reports.
func baseUnitsPerAmountUnit(name corev1.ResourceName) int64 {
	if name == corev1.ResourceCPU {
		return nanoPerUnit / 1000
	}
	return nanoPerUnit
}

// Decimal is an exact fractional resource amount, counted in 10^-9 of the unit
// the API reports the resource in. It is what AdmissionFairSharing keeps its
// decayed history and pending penalties in; quota accounting stays on Amount,
// which is integral. The scale is fixed, so repeated decay cannot grow it.
//
// The count is held in an Amount, which supplies the exact int64/big.Int
// arithmetic and keeps Decimal uncomparable with ==. It is a named field rather
// than embedded, so that Amount's unit-dependent methods, such as
// AsApproximateFloat64 and MarshalJSON, do not apply to a Decimal.
type Decimal struct {
	nano Amount
}

// decimalFromBig takes ownership of v, which the caller must not modify.
func decimalFromBig(v *big.Int) Decimal { return Decimal{nano: fromBig(v)} }

// decimalFromAmount converts an Amount of name, held in the unit the resource
// is accounted in, without going through a Quantity, so nothing is capped.
func decimalFromAmount(name corev1.ResourceName, a Amount) Decimal {
	return Decimal{nano: a.MulInt64(baseUnitsPerAmountUnit(name))}
}

func (d Decimal) big() *big.Int         { return d.nano.big() }
func (d Decimal) Add(o Decimal) Decimal { return Decimal{nano: d.nano.Add(o.nano)} }
func (d Decimal) Sub(o Decimal) Decimal { return Decimal{nano: d.nano.Sub(o.nano)} }
func (d Decimal) IsZero() bool          { return d.nano.Sign() == 0 }
func (d Decimal) Equal(o Decimal) bool  { return d.nano.Equal(o.nano) }

// MulFloatRoundDown returns d * f, rounded towards zero at the scale: f is taken
// as the shortest decimal reading back as the same float64, the product is
// formed exactly, and only then are the digits past the scale dropped. Rounding
// towards zero is what keeps a decayed value from settling above the usage it
// decays towards (#13621). It panics on a non-finite factor.
func (d Decimal) MulFloatRoundDown(f float64) Decimal {
	mantissa, exp := decimalParts(f)
	product := new(big.Int).Mul(d.big(), mantissa)
	if exp == 0 {
		return decimalFromBig(product)
	}
	return decimalFromBig(product.Quo(product, pow10(-exp)))
}

// pow10 returns 10^n.
func pow10(n int) *big.Int {
	return new(big.Int).Exp(ten, big.NewInt(int64(n)), nil)
}

// decimalParts returns m and e with f's shortest decimal form equal to m * 10^e.
func decimalParts(f float64) (*big.Int, int) {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	exp := 0
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		exp = -(len(s) - dot - 1)
		s = s[:dot] + s[dot+1:]
	}
	m, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(fmt.Sprintf("MulFloatRoundDown called with a non-finite factor: %v", f))
	}
	return m, exp
}

var invScale = math.Pow10(-scale)

// AsApproximateFloat64 matches Quantity.AsApproximateFloat64 at scale 9 to
// preserve fair-sharing score compatibility.
func (d Decimal) AsApproximateFloat64() float64 {
	if v, ok := d.nano.asInt64(); ok {
		return float64(v) * invScale
	}
	base, _ := new(big.Float).SetInt(d.nano.large).Float64()
	return base * invScale
}

// decimalFromQuantity converts q, the form the status carries, into base
// units. Digits past the scale are dropped towards zero; a status written by
// Kueue has none. AsDec can hand back the Quantity's own inf.Dec, so the
// unscaled value is copied rather than stored.
func decimalFromQuantity(q resource.Quantity) Decimal {
	// A zero can keep any exponent, and aligning 0e10000000 would build 10^10000009.
	if q.IsZero() {
		return Decimal{}
	}
	dec := q.AsDec()
	unscaled, s := dec.UnscaledBig(), int(dec.Scale())
	switch {
	case s == scale:
		return decimalFromBig(new(big.Int).Set(unscaled))
	case s < scale:
		return decimalFromBig(new(big.Int).Mul(unscaled, pow10(scale-s)))
	default:
		return decimalFromBig(new(big.Int).Quo(unscaled, pow10(s-scale)))
	}
}

// AsQuantity returns d in the form the status carries, an inf.Dec at the scale,
// exact at any magnitude. inf.Dec copies the unscaled value it is given, so the
// Quantity cannot alias the big.Int behind d.
func (d Decimal) AsQuantity() resource.Quantity {
	format := resource.DecimalSI
	if d.needsDecimalExponent() {
		format = resource.DecimalExponent
	}
	return *resource.NewDecimalQuantity(*inf.NewDecBig(d.big(), scale), format)
}

var noSISuffixNano = pow10(21 + scale)

// needsDecimalExponent reports whether d is a multiple of 10^21 units, which
// DecimalSI writes without its exponent before Kubernetes 1.38
// (kubernetes/kubernetes#140459).
func (d Decimal) needsDecimalExponent() bool {
	if d.nano.large == nil {
		return false
	}
	return new(big.Int).Rem(d.nano.large, noSISuffixNano).Sign() == 0
}

func (d Decimal) String() string {
	q := d.AsQuantity()
	return q.String()
}

// Resources is a ledger's worth of Decimals, one per resource.
type Resources map[corev1.ResourceName]Decimal

// ResourcesFromRequests converts requests into base units, resource by resource.
func ResourcesFromRequests(requests Requests) Resources {
	if requests == nil || requests.IsEmpty() {
		return nil
	}
	r := make(Resources, requests.Len())
	for name, a := range requests.Iter() {
		r[name] = decimalFromAmount(name, a)
	}
	return r
}

// ToResources sums the flavors of each resource and converts each total into
// base units, so nothing is narrowed before the sum.
func (frq FlavorResourceQuantities) ToResources() Resources {
	if len(frq) == 0 {
		return nil
	}
	exact := make(map[corev1.ResourceName]Amount, len(frq))
	for fr, amount := range frq {
		exact[fr.Resource] = exact[fr.Resource].Add(amount)
	}
	r := make(Resources, len(exact))
	for name, amount := range exact {
		r[name] = decimalFromAmount(name, amount)
	}
	return r
}

// FromResourceList converts each Quantity in rl with decimalFromQuantity. A
// nil list stays nil.
func FromResourceList(rl corev1.ResourceList) Resources {
	if rl == nil {
		return nil
	}
	r := make(Resources, len(rl))
	for name, q := range rl {
		r[name] = decimalFromQuantity(q)
	}
	return r
}

// AsResourceList converts each Decimal in r with AsQuantity. A nil map stays
// nil.
func (r Resources) AsResourceList() corev1.ResourceList {
	if r == nil {
		return nil
	}
	rl := make(corev1.ResourceList, len(r))
	for name, d := range r {
		rl[name] = d.AsQuantity()
	}
	return rl
}

// Add returns a new map holding r + o for every resource in either. As with
// MergeResourceListKeepSum, a nil r gives a copy of o.
func (r Resources) Add(o Resources) Resources {
	if r == nil {
		return maps.Clone(o)
	}
	sum := maps.Clone(r)
	for name, d := range o {
		sum[name] = sum[name].Add(d)
	}
	return sum
}

// Sub returns a new map holding r - o for every resource in either.
func (r Resources) Sub(o Resources) Resources {
	diff := maps.Clone(r)
	if diff == nil {
		diff = make(Resources, len(o))
	}
	for name, d := range o {
		diff[name] = diff[name].Sub(d)
	}
	return diff
}

// MulFloatRoundDown returns a new map with every Decimal multiplied by f. A nil
// map stays nil.
func (r Resources) MulFloatRoundDown(f float64) Resources {
	if r == nil {
		return nil
	}
	out := make(Resources, len(r))
	for name, d := range r {
		out[name] = d.MulFloatRoundDown(f)
	}
	return out
}

// MarshalLog logs r as the ResourceList it stands for, since a Decimal has no
// JSON form of its own.
func (r Resources) MarshalLog() any {
	return r.AsResourceList()
}
