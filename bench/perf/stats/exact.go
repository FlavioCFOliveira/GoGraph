package stats

import (
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// DecimalString writes r without rounding whenever that is possible: exactly,
// as a plain decimal, when its decimal expansion terminates (its reduced
// denominator has no prime factor other than 2 and 5), so a median of
// integers or of decimals is printed digit for digit. A quotient whose
// expansion never terminates (100/3) cannot be written exactly in decimal; it
// is written as the shortest decimal that reads back as the float64 nearest
// to r, with no exponent. No value is ever scaled by a power of ten in binary,
// so no binary noise is introduced.
func DecimalString(r *big.Rat) string {
	d := new(big.Int).Set(r.Denom()) // positive, and r is reduced
	twos := d.TrailingZeroBits()
	d.Rsh(d, twos)
	var fives uint
	five, q, m := big.NewInt(5), new(big.Int), new(big.Int)
	for {
		q.QuoRem(d, five, m)
		if m.Sign() != 0 {
			break
		}
		d.Set(q)
		fives++
	}
	if d.Cmp(big.NewInt(1)) != 0 {
		f, _ := r.Float64()
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	s := r.FloatString(int(max(twos, fives)))
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "-0" {
		s = "0"
	}
	return s
}

// RatOf returns the exact value of the decimal that strconv writes for v as
// its shortest representation: the value a reader of that text means. It is
// nil for NaN and infinities.
func RatOf(v float64) *big.Rat {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64)) // always a valid decimal
	return r
}

// MedianRat returns the exact median of vals: the middle value, or the exact
// mean of the middle pair for an even count. vals is sorted in place; an
// empty vals returns nil.
func MedianRat(vals []*big.Rat) *big.Rat {
	n := len(vals)
	if n == 0 {
		return nil
	}
	slices.SortFunc(vals, func(a, b *big.Rat) int { return a.Cmp(b) })
	if n%2 == 1 {
		return new(big.Rat).Set(vals[n/2])
	}
	m := new(big.Rat).Add(vals[n/2-1], vals[n/2])
	return m.Quo(m, big.NewRat(2, 1))
}

// RateRat returns count·1e9/ns exactly: a count per second from a count and
// a duration in nanoseconds. ns must be positive.
func RateRat(count, ns int64) *big.Rat {
	num := new(big.Int).Mul(big.NewInt(count), big.NewInt(1e9))
	return new(big.Rat).SetFrac(num, big.NewInt(ns))
}

// Rate returns the float64 nearest to count·1e9/ns, the correctly rounded
// value of the exact quotient (float64(count)*1e9 alone rounds once a count
// exceeds about nine million, and the division then rounds again). It
// returns 0 when ns is not positive.
func Rate(count, ns int64) float64 {
	if ns <= 0 {
		return 0
	}
	f, _ := RateRat(count, ns).Float64()
	return f
}

// exactSum accumulates float64 values without rounding: every finite float64
// is an integer multiple of 2^-1074, so the sum, scaled by 2^off, is an
// integer (a Kulisch accumulator). x² is accumulated with twice the offset.
type exactSum struct {
	off uint
	acc big.Int
	tmp big.Int
}

// add adds m·2^e, an exact float64 decomposition.
func (s *exactSum) add(m *big.Int, e int) {
	s.tmp.Lsh(m, uint(e+int(s.off)))
	s.acc.Add(&s.acc, &s.tmp)
}

func (s *exactSum) rat() *big.Rat {
	return new(big.Rat).SetFrac(new(big.Int).Set(&s.acc), new(big.Int).Lsh(big.NewInt(1), s.off))
}

// decompose returns m and e with x = m·2^e exactly, m a 54-bit signed integer.
func decompose(x float64) (int64, int) {
	frac, exp := math.Frexp(x) // x = frac·2^exp, 0.5 ≤ |frac| < 1
	return int64(frac * (1 << 53)), exp - 53
}

// ratFloat returns the float64 nearest to r.
func ratFloat(r *big.Rat) float64 {
	f, _ := r.Float64()
	return f
}
