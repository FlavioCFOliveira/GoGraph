package oracle

import (
	"math"
	"math/rand/v2"
	"unsafe"
)

// WeightKind selects the weights a domain draws.
//
// Every kind but [WeightReal] is exact: weights are dyadic rationals k/2^j with
// |k| ≤ 2^20 and j ≤ 10 for float64, |k| ≤ 2^10 and j ≤ 4 for float32, and
// integers for the other types, so a sum of up to 2^12 (float64) or 2^6
// (float32) weights is representable and the order of additions cannot change
// it. Integer weights are at most max(W)/(4·N) (and 2^20), so no path, tree or
// potential of the graph overflows W; for int8 this holds up to N = 31.
type WeightKind uint8

const (
	// WeightNonNeg draws weights ≥ 0, half of them small integers so that
	// equal-cost alternatives occur. It is the default.
	WeightNonNeg WeightKind = iota
	// WeightPositive draws weights > 0 (weighted betweenness needs them).
	// DomainZeroW and DomainNegZero still place their zeros.
	WeightPositive
	// WeightUnit gives every arc weight 1.
	WeightUnit
	// WeightReal draws non-dyadic reals in [0, 1000), for the comparisons
	// that need a rounding tolerance. Integer types draw as WeightNonNeg.
	WeightReal
)

// isFloat reports whether W is a floating-point type.
func isFloat[W Weight]() bool {
	one := W(1)
	return one/W(2) != 0
}

// isUnsigned reports whether W is an unsigned integer type.
func isUnsigned[W Weight]() bool {
	var zero W
	return zero-1 > zero
}

// maxInt returns the largest value of integer type W, capped at 2^63−1.
func maxInt[W Weight]() int64 {
	var zero W
	bits := 8 * int(unsafe.Sizeof(zero)) // unsafe.Sizeof only reads the type's size
	if !isUnsigned[W]() {
		bits--
	}
	if bits >= 63 {
		return math.MaxInt64
	}
	return int64(1)<<bits - 1
}

// scale returns the largest numerator and the largest denominator exponent of
// the dyadic weights of a graph of n ids.
func scale[W Weight](n int) (num int64, exp int) {
	var zero W
	switch {
	case isFloat[W]() && unsafe.Sizeof(zero) == 4:
		return 1 << 10, 4
	case isFloat[W]():
		return 1 << 20, 10
	default:
		return max(1, min(1<<20, maxInt[W]()/int64(4*max(n, 1)))), 0
	}
}

// dyadic draws a weight in [lo/2^j, num/2^j]: with probability 1/2 an integer
// at most 4, otherwise any dyadic of the range.
func dyadic[W Weight](r *rand.Rand, lo, num int64, exp int) W {
	lo = min(lo, num)
	if r.IntN(2) == 0 {
		return W(lo + r.Int64N(min(num, 4)-lo+1))
	}
	k := lo + r.Int64N(num-lo+1)
	return W(k) / W(int64(1)<<r.IntN(exp+1))
}

// sampler returns the weight generator of kind for a graph of n ids.
func sampler[W Weight](r *rand.Rand, kind WeightKind, n int) func() W {
	num, exp := scale[W](n)
	switch {
	case kind == WeightUnit:
		return func() W { return 1 }
	case kind == WeightPositive:
		return func() W { return dyadic[W](r, 1, num, exp) }
	case kind == WeightReal && isFloat[W]():
		return func() W { return W(r.Float64() * 1000) }
	default:
		return func() W { return dyadic[W](r, 0, num, exp) }
	}
}
