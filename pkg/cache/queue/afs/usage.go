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
	"fmt"
	"maps"
	"math"
	"math/big"
	"strconv"
	"strings"

	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"sigs.k8s.io/kueue/pkg/resources"
)

// scale is the precision #13621 gave AdmissionFairSharing, and the finest a
// Quantity carries.
const scale = 9

const nanoPerUnit = 1_000_000_000

// A resources.Amount counts CPU in milli and other resources in the units the
// API reports.
func baseUnitsPerAmountUnit(name corev1.ResourceName) int64 {
	if name == corev1.ResourceCPU {
		return nanoPerUnit / 1000
	}
	return nanoPerUnit
}

// nanoAmount is an exact resource amount in billionths of the unit the API
// reports. Unlike resources.Amount, it holds fractional amounts.
type nanoAmount struct {
	// Reuses Amount's arithmetic without exposing its unit-dependent methods.
	nano resources.Amount
}

func nanoAmountFromBig(v *big.Int) nanoAmount { return nanoAmount{nano: resources.AmountFromBigInt(v)} }

// nanoAmountFromAmount converts a exactly, without capping it at the int64 range.
func nanoAmountFromAmount(name corev1.ResourceName, a resources.Amount) nanoAmount {
	return nanoAmount{nano: a.MulInt64(baseUnitsPerAmountUnit(name))}
}

func (d nanoAmount) big() *big.Int               { return d.nano.BigInt() }
func (d nanoAmount) Add(o nanoAmount) nanoAmount { return nanoAmount{nano: d.nano.Add(o.nano)} }
func (d nanoAmount) Sub(o nanoAmount) nanoAmount { return nanoAmount{nano: d.nano.Sub(o.nano)} }
func (d nanoAmount) IsZero() bool                { return d.nano.Sign() == 0 }
func (d nanoAmount) Equal(o nanoAmount) bool     { return d.nano.Equal(o.nano) }

// MulFloatRoundDown multiplies d exactly by f's shortest decimal form and
// truncates towards zero at the scale, so a decayed value never settles above
// the usage it decays towards (#13621). It panics on a non-finite factor.
func (d nanoAmount) MulFloatRoundDown(f float64) nanoAmount {
	mantissa, exp := decimalParts(f)
	product := new(big.Int).Mul(d.big(), mantissa)
	if exp == 0 {
		return nanoAmountFromBig(product)
	}
	return nanoAmountFromBig(product.Quo(product, pow10(-exp)))
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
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

var invScale = math.Pow10(-scale) // bit-for-bit equal to 1e-9

// AsApproximateFloat64 matches Quantity.AsApproximateFloat64 at scale 9 to
// preserve fair-sharing score compatibility.
func (d nanoAmount) AsApproximateFloat64() float64 {
	if v, ok := d.nano.Int64(); ok {
		return float64(v) * invScale
	}
	base, _ := new(big.Float).SetInt(d.big()).Float64()
	return base * invScale
}

// nanoAmountFromQuantity truncates digits past the scale towards zero and does
// not alias q's storage.
func nanoAmountFromQuantity(q resource.Quantity) nanoAmount {
	// A zero can carry any exponent; aligning it would build a huge power of ten.
	if q.IsZero() {
		return nanoAmount{}
	}
	dec := q.AsDec()
	unscaled, s := dec.UnscaledBig(), int(dec.Scale())
	switch {
	case s == scale:
		return nanoAmountFromBig(unscaled)
	case s < scale:
		return nanoAmountFromBig(new(big.Int).Mul(unscaled, pow10(scale-s)))
	default:
		return nanoAmountFromBig(new(big.Int).Quo(unscaled, pow10(s-scale)))
	}
}

// AsQuantity returns an exact scale-9 Quantity that does not alias d.
func (d nanoAmount) AsQuantity() resource.Quantity {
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
func (d nanoAmount) needsDecimalExponent() bool {
	if _, ok := d.nano.Int64(); ok {
		return false
	}
	return new(big.Int).Rem(d.big(), noSISuffixNano).Sign() == 0
}

func (d nanoAmount) String() string {
	q := d.AsQuantity()
	return q.String()
}

// Usage holds fractional amounts keyed by resource name.
type Usage map[corev1.ResourceName]nanoAmount

// UsageFromRequests converts requests without narrowing them.
func UsageFromRequests(requests resources.Requests) Usage {
	if requests == nil || requests.IsEmpty() {
		return nil
	}
	r := make(Usage, requests.Len())
	for name, a := range requests.Iter() {
		r[name] = nanoAmountFromAmount(name, a)
	}
	return r
}

// UsageFromFlavorQuantities sums each resource across flavors without narrowing.
func UsageFromFlavorQuantities(frq resources.FlavorResourceQuantities) Usage {
	if len(frq) == 0 {
		return nil
	}
	exact := make(map[corev1.ResourceName]resources.Amount, len(frq))
	for fr, amount := range frq {
		exact[fr.Resource] = exact[fr.Resource].Add(amount)
	}
	r := make(Usage, len(exact))
	for name, amount := range exact {
		r[name] = nanoAmountFromAmount(name, amount)
	}
	return r
}

// UsageFromResourceList truncates digits past the scale towards zero. A nil list
// stays nil.
func UsageFromResourceList(rl corev1.ResourceList) Usage {
	if rl == nil {
		return nil
	}
	r := make(Usage, len(rl))
	for name, q := range rl {
		r[name] = nanoAmountFromQuantity(q)
	}
	return r
}

// AsResourceList converts r to exact Quantities. A nil map stays nil.
func (r Usage) AsResourceList() corev1.ResourceList {
	if r == nil {
		return nil
	}
	rl := make(corev1.ResourceList, len(r))
	for name, d := range r {
		rl[name] = d.AsQuantity()
	}
	return rl
}

// Add returns r + o per resource without modifying either. A nil r gives a copy
// of o.
func (r Usage) Add(o Usage) Usage {
	if r == nil {
		return maps.Clone(o)
	}
	sum := maps.Clone(r)
	for name, d := range o {
		sum[name] = sum[name].Add(d)
	}
	return sum
}

// Sub returns r - o per resource without modifying either.
func (r Usage) Sub(o Usage) Usage {
	diff := maps.Clone(r)
	if diff == nil {
		diff = make(Usage, len(o))
	}
	for name, d := range o {
		diff[name] = diff[name].Sub(d)
	}
	return diff
}

// MulFloatRoundDown returns a scaled copy of r. A nil map stays nil.
func (r Usage) MulFloatRoundDown(f float64) Usage {
	if r == nil {
		return nil
	}
	out := make(Usage, len(r))
	for name, d := range r {
		out[name] = d.MulFloatRoundDown(f)
	}
	return out
}

// IsZero reports whether r has no non-zero resource amounts.
func (r Usage) IsZero() bool {
	for _, d := range r {
		if !d.IsZero() {
			return false
		}
	}
	return true
}

// MarshalLog logs r as a ResourceList.
func (r Usage) MarshalLog() any {
	return r.AsResourceList()
}
