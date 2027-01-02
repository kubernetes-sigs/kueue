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
	"cmp"
	"encoding/json"
	"math"
	"math/big"
	"strconv"

	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Amount is an exact integer resource amount, in the unit the resource is
// accounted in: milli for CPU and for registered DRA fractional capacity
// resources, whole units for everything else (see AccountingScale). Equal
// amounts are held the same way however they were reached.
type Amount struct {
	// Makes Amount uncomparable: == would compare the pointer in large.
	_ [0]func()
	// small holds the value while it fits an int64.
	small int64
	// large holds it otherwise. It is never mutated, since maps of Amounts
	// are cloned shallowly and a snapshot shares it with the cache.
	large *big.Int
}

var (
	one         = big.NewInt(1)
	ten         = big.NewInt(10)
	thousand    = big.NewRat(1000, 1)
	thousandInt = big.NewInt(1000)

	// The largest magnitude a single Quantity holds, in the unit it reports.
	maxQuantityInt = big.NewInt(math.MaxInt64)

	// A Quantity holds at most MaxInt64 in magnitude in the unit it reports,
	// and a milli-accounted resource is reported in whole units, so this is
	// that ceiling in milli.
	maxMilliAmount = new(big.Int).Mul(maxQuantityInt, thousandInt)
)

// maxQuantityDigits is how many decimal digits maxQuantityInt has.
const maxQuantityDigits = 19

// maxExactFloat64Int is the largest integer magnitude a float64 holds exactly.
const maxExactFloat64Int = 1 << 53

// NewAmount returns the Amount for v.
func NewAmount(v int64) Amount {
	return Amount{small: v}
}

// fromBig returns the Amount for v, in an int64 when it fits one. It takes
// ownership of v: a value past int64 is kept by pointer and never copied.
func fromBig(v *big.Int) Amount {
	if v.IsInt64() {
		return Amount{small: v.Int64()}
	}
	return Amount{large: v}
}

// AmountFromBigInt returns the Amount for v without aliasing it.
func AmountFromBigInt(v *big.Int) Amount {
	if v.IsInt64() {
		return Amount{small: v.Int64()}
	}
	return Amount{large: new(big.Int).Set(v)}
}

// BigInt returns a as a *big.Int that does not alias a.
func (a Amount) BigInt() *big.Int {
	if a.large != nil {
		return new(big.Int).Set(a.large)
	}
	return big.NewInt(a.small)
}

// big returns a as a *big.Int the caller may not modify.
func (a Amount) big() *big.Int {
	if a.large != nil {
		return a.large
	}
	return big.NewInt(a.small)
}

// AmountFromQuantity converts q into the unit name is accounted in (see
// AccountingScale), capped at the magnitude AmountQuantity can report back. A positive
// quantity up to the limit stays on Value or MilliValue, which cannot overflow
// there and round up as scaledBig does. Past it, for a negative quantity, and
// for an exponent far from zero, the decimal path keeps the exact amount or
// the Quantity cap.
func AmountFromQuantity(name corev1.ResourceName, q resource.Quantity) Amount {
	if q.IsZero() {
		return Amount{}
	}
	milli := AccountingScale(name) == 3
	limit := int64(math.MaxInt64)
	if milli {
		limit = math.MaxInt64 / 1000
	}
	// CmpInt64 builds 10^n to align a large exponent n, while the float
	// estimate turns it into 0 or a value past the limit without that cost.
	if f := q.AsApproximateFloat64(); f > 0 && f <= float64(limit) && q.CmpInt64(limit) <= 0 {
		if milli {
			return NewAmount(q.MilliValue())
		}
		return NewAmount(q.Value())
	}
	return fromBig(scaledBig(name, q))
}

// scaledBig returns the quantity in the unit the resource is accounted in,
// rounding away from zero the way Quantity.Value and MilliValue do. It reads
// the decimal the Quantity holds rather than those two, which document that
// they may overflow: at the smallest int64 milliCPU, MilliValue returns zero.
// The parser caps the binary spelling at the Quantity ceiling and not the
// decimal one, so the bound below is applied to both spellings.
func scaledBig(name corev1.ResourceName, q resource.Quantity) *big.Int {
	d := q.AsDec()
	unscaled := new(big.Int).Set(d.UnscaledBig())
	if unscaled.Sign() == 0 {
		return unscaled
	}
	// Bounded in the unit the API reports, which for CPU is cores, before the
	// conversion into the unit it is accounted in. MaxInt64 cores is a legal
	// Quantity whose milli value is not a legal one, and that is the case the
	// exact amount exists for.
	if exceedsQuantity(unscaled, -int64(d.Scale())) {
		return quantityCapAmount(name, unscaled.Sign())
	}
	exp := -int64(d.Scale())
	exp += int64(AccountingScale(name))
	if scaledIsBelowOne(unscaled, exp) {
		// Rounds away from zero, and the divisor below can be too large to build.
		return big.NewInt(int64(unscaled.Sign()))
	}
	if exp >= 0 {
		return unscaled.Mul(unscaled, new(big.Int).Exp(ten, big.NewInt(exp), nil))
	}
	quo, rem := new(big.Int).QuoRem(unscaled, new(big.Int).Exp(ten, big.NewInt(-exp), nil), new(big.Int))
	switch rem.Sign() {
	case 1:
		quo.Add(quo, one)
	case -1:
		quo.Sub(quo, one)
	}
	return quo
}

// Add returns a + b.
func (a Amount) Add(b Amount) Amount {
	if a.large == nil && b.large == nil {
		if sum, ok := addInt64(a.small, b.small); ok {
			return Amount{small: sum}
		}
	}
	return fromBig(new(big.Int).Add(a.big(), b.big()))
}

// AddInt64 returns a + v.
func (a Amount) AddInt64(v int64) Amount {
	return a.Add(Amount{small: v})
}

// Sub returns a - b.
func (a Amount) Sub(b Amount) Amount {
	if a.large == nil && b.large == nil {
		if diff, ok := subInt64(a.small, b.small); ok {
			return Amount{small: diff}
		}
	}
	return fromBig(new(big.Int).Sub(a.big(), b.big()))
}

// SubInt64 returns a - v.
func (a Amount) SubInt64(v int64) Amount {
	return a.Sub(Amount{small: v})
}

// MulInt64 returns a * v.
func (a Amount) MulInt64(v int64) Amount {
	if v == 0 || a.Sign() == 0 {
		return Amount{}
	}
	if a.large == nil {
		if prod, ok := mulInt64(a.small, v); ok {
			return Amount{small: prod}
		}
	}
	return fromBig(new(big.Int).Mul(a.big(), big.NewInt(v)))
}

// QuoInt64 returns a / v, truncated toward zero. It panics when v is zero.
func (a Amount) QuoInt64(v int64) Amount {
	if v == 0 {
		panic("division by zero")
	}
	if a.large == nil {
		if quo, ok := quoInt64(a.small, v); ok {
			return Amount{small: quo}
		}
	}
	return fromBig(new(big.Int).Quo(a.big(), big.NewInt(v)))
}

// Quo returns a / b, truncated toward zero. It panics when b is zero.
func (a Amount) Quo(b Amount) Amount {
	if b.Sign() == 0 {
		panic("division by zero")
	}
	if a.large == nil && b.large == nil {
		if quo, ok := quoInt64(a.small, b.small); ok {
			return Amount{small: quo}
		}
	}
	return fromBig(new(big.Int).Quo(a.big(), b.big()))
}

// RemInt64 returns a % v, with the sign of a, matching integer remainder.
// It panics when v is zero.
func (a Amount) RemInt64(v int64) Amount {
	if v == 0 {
		panic("division by zero")
	}
	if a.large == nil {
		if a.small == math.MinInt64 && v == -1 {
			// The quotient does not fit an int64, and the remainder is zero.
			return Amount{}
		}
		return Amount{small: a.small % v}
	}
	return fromBig(new(big.Int).Rem(a.big(), big.NewInt(v)))
}

// addInt64 returns x + y, and false when the sum leaves the int64 range.
func addInt64(x, y int64) (int64, bool) {
	sum := x + y
	if (x > 0 && y > 0 && sum < 0) || (x < 0 && y < 0 && sum >= 0) {
		return 0, false
	}
	return sum, true
}

// subInt64 returns x - y, and false when the difference leaves the int64 range.
func subInt64(x, y int64) (int64, bool) {
	if y == math.MinInt64 {
		return 0, false
	}
	return addInt64(x, -y)
}

// mulInt64 returns x * y, and false when the product leaves the int64 range.
func mulInt64(x, y int64) (int64, bool) {
	if x == 0 || y == 0 {
		return 0, true
	}
	// MinInt64 * -1 is one past MaxInt64. The wrapping product compares equal
	// to the dividend, so the division check below would miss it.
	if (x == -1 && y == math.MinInt64) || (y == -1 && x == math.MinInt64) {
		return 0, false
	}
	prod := x * y
	if prod/y != x {
		return 0, false
	}
	return prod, true
}

// quoInt64 returns x / y, truncated toward zero, and false when the quotient
// leaves the int64 range. It panics when y is zero.
func quoInt64(x, y int64) (int64, bool) {
	if y == 0 {
		panic("division by zero")
	}
	if x == math.MinInt64 && y == -1 {
		return 0, false
	}
	return x / y, true
}

// Cmp returns -1 / 0 / +1 like bytes.Compare.
func (a Amount) Cmp(b Amount) int {
	if a.large == nil && b.large == nil {
		return cmp.Compare(a.small, b.small)
	}
	// Only a value outside the int64 range is held in large, so against one
	// held in small its sign is already the answer.
	switch {
	case b.large == nil:
		return a.large.Sign()
	case a.large == nil:
		return -b.large.Sign()
	default:
		return a.large.Cmp(b.large)
	}
}

// CmpInt64 returns -1 / 0 / +1 for a against v.
func (a Amount) CmpInt64(v int64) int {
	return a.Cmp(Amount{small: v})
}

// Sign returns -1, 0 or +1 for a negative, zero or positive amount.
func (a Amount) Sign() int {
	if a.large != nil {
		return a.large.Sign()
	}
	return cmp.Compare(a.small, 0)
}

// Int64 returns a as an int64, and false when it does not fit one.
func (a Amount) Int64() (int64, bool) {
	return a.asInt64()
}

// asInt64 returns a as an int64, and false when it does not fit one.
func (a Amount) asInt64() (int64, bool) {
	if a.large != nil {
		return 0, false
	}
	return a.small, true
}

// asSaturatedInt64 returns a clamped to the int64 range. Only the boundaries
// that have no way to report a refusal should use it.
func (a Amount) asSaturatedInt64() int64 {
	if a.large == nil {
		return a.small
	}
	if a.large.Sign() > 0 {
		return math.MaxInt64
	}
	return math.MinInt64
}

// AsApproximateFloat64 returns the amount in the resource's standard unit,
// converting milli-accounted amounts back from milli. Preserve the previous
// unlimited threshold for each resource, including large whole DRA charges.
func (a Amount) AsApproximateFloat64(name corev1.ResourceName) float64 {
	if name != corev1.ResourceCPU && AccountingScale(name) == 3 {
		if a.large == nil {
			return float64(a.small) / 1000
		}
		if a.large.Cmp(maxMilliAmount) >= 0 {
			return math.Inf(1)
		}
		if a.large.CmpAbs(maxMilliAmount) > 0 {
			return float64(math.MinInt64)
		}
		f, _ := new(big.Rat).SetFrac(a.large, thousandInt).Float64()
		return f
	}
	if a.CmpInt64(math.MaxInt64) >= 0 {
		return math.Inf(1)
	}
	f := float64(a.asSaturatedInt64())
	if name == corev1.ResourceCPU {
		return f / 1000
	}
	return f
}

// PerThousandOf returns a over b in thousandths as a float64, or 0 when b is
// zero. The division is taken on the exact values and only the result is
// rounded, so operands past the range float64 holds exactly do not move the
// answer.
func (a Amount) PerThousandOf(b Amount) float64 {
	if b.Sign() == 0 {
		return 0
	}
	// Both operands are exact in float64 and the scale is applied without
	// leaving that range, so the IEEE division is already the correctly
	// rounded result that the exact ratio converts to.
	if a.large == nil && b.large == nil &&
		absAtMost(a.small, maxExactFloat64Int/1000) && absAtMost(b.small, maxExactFloat64Int) {
		return float64(a.small*1000) / float64(b.small)
	}
	r := new(big.Rat).SetFrac(a.big(), b.big())
	r.Mul(r, thousand)
	f, _ := r.Float64()
	return f
}

// exceedsQuantity reports whether the magnitude of unscaled x 10^exp is past
// what a Quantity holds. It answers from the digit count wherever it can: a
// short exponent spelling reaches a scale of two billion, and building that
// power of ten to compare is the allocation the bound exists to prevent.
func exceedsQuantity(unscaled *big.Int, exp int64) bool {
	abs := new(big.Int).Abs(unscaled)
	switch digits := int64(len(abs.String())); {
	case digits+exp < maxQuantityDigits:
		return false
	case digits+exp > maxQuantityDigits:
		return true
	case exp >= 0:
		// Within one power of ten of the ceiling, so the shorter side is scaled
		// up to meet the other. Either power is at most as long as the mantissa,
		// and scaling the ceiling up rather than the mantissa down keeps the
		// fraction that decides the comparison.
		abs.Mul(abs, new(big.Int).Exp(ten, big.NewInt(exp), nil))
		return abs.Cmp(maxQuantityInt) > 0
	default:
		limit := new(big.Int).Mul(maxQuantityInt, new(big.Int).Exp(ten, big.NewInt(-exp), nil))
		return abs.Cmp(limit) > 0
	}
}

// scaledIsBelowOne reports whether the magnitude of unscaled x 10^exp is under
// one, which is the other end of the same scale: the divisor would be the power
// of ten the check above refuses to build.
func scaledIsBelowOne(unscaled *big.Int, exp int64) bool {
	return exp < 0 && -exp >= int64(len(new(big.Int).Abs(unscaled).String()))
}

// quantityCapAmount is the largest amount one Quantity expresses, with sign, in
// the unit the resource is accounted in.
func quantityCapAmount(name corev1.ResourceName, sign int) *big.Int {
	limit := maxQuantityInt
	if AccountingScale(name) == 3 {
		limit = maxMilliAmount
	}
	capped := new(big.Int).Set(limit)
	if sign < 0 {
		capped.Neg(capped)
	}
	return capped
}

// absAtMost reports whether the magnitude of v is at most limit. MinInt64
// cannot be negated, so both ends are compared rather than an absolute taken.
func absAtMost(v, limit int64) bool {
	return v <= limit && v >= -limit
}

// milliDec returns a as a decimal at milli scale, and false when its magnitude
// is past what a Quantity carries. Only milli-accounted resources use it, where
// the amount is held in milli. inf copies the value it is handed, so passing the
// stored pointer does not expose it.
func (a Amount) milliDec() (*inf.Dec, bool) {
	v := a.big()
	if v.CmpAbs(maxMilliAmount) > 0 {
		return nil, false
	}
	return inf.NewDecBig(v, 3), true
}

// MinAmount returns the smaller of a and b.
func MinAmount(a, b Amount) Amount {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}

// MaxAmount returns the larger of a and b.
func MaxAmount(a, b Amount) Amount {
	if a.Cmp(b) > 0 {
		return a
	}
	return b
}

// MarshalJSON writes a as a JSON number while it fits an int64, which is the
// shape map[ResourceName]int64 used to produce, and as a decimal string past
// that so two amounts do not collapse into one float.
func (a Amount) MarshalJSON() ([]byte, error) {
	if a.large == nil {
		return json.Marshal(a.small)
	}
	return json.Marshal(a.large.String())
}

// String formats the Amount in the unit it is accounted in.
func (a Amount) String() string {
	if a.large == nil {
		return strconv.FormatInt(a.small, 10)
	}
	return a.large.String()
}

// Equal reports whether a and b are the same number. go-cmp reaches this
// rather than comparing the unexported fields, which would answer for the
// pointer in large.
func (a Amount) Equal(b Amount) bool {
	return a.Cmp(b) == 0
}
