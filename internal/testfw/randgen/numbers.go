package randgen

import (
	"math"
	"math/rand/v2"
)

// category is one bias class of the numeric generators. The weights, in
// percent, are those of randomizedtesting's BiasedNumbers (EVIL_RANGE_LEFT 1,
// EVIL_RANGE_RIGHT 1, EVIL_VERY_CLOSE_RANGE_ENDS 20, EVIL_ZERO_OR_NEAR 5,
// EVIL_SIMPLE_PROPORTION 10, EVIL_RANDOM_REPRESENTATION_BITS 10, uniform for the
// remaining 53). Float64 adds catSpecial, taken from the uniform share.
type category uint8

const (
	catLeft category = iota
	catRight
	catNearEnds
	catZero
	catProportion
	catBits
	catSpecial
	catUniform
	numCategories
)

// intWeights and floatWeights are the category weights in percent, indexed by
// category; each sums to 100.
var (
	intWeights   = [numCategories]int{catLeft: 1, catRight: 1, catNearEnds: 20, catZero: 5, catProportion: 10, catBits: 10, catSpecial: 0, catUniform: 53}
	floatWeights = [numCategories]int{catLeft: 1, catRight: 1, catNearEnds: 20, catZero: 5, catProportion: 10, catBits: 10, catSpecial: 5, catUniform: 48}
)

// maxNearSteps bounds the distance, in units (integers) or ULPs (floats),
// of a catNearEnds value from its bound.
const maxNearSteps = 16

// proportions are the simple fractions num/den of a range catProportion picks.
var proportions = [...][2]uint64{{1, 2}, {1, 3}, {1, 4}, {1, 10}, {2, 3}, {3, 4}}

// pickCategory draws a category with the given weights.
func pickCategory(r *rand.Rand, w *[numCategories]int) category {
	n := r.IntN(100)
	for c := range numCategories {
		if n < w[c] {
			return c
		}
		n -= w[c]
	}
	return catUniform
}

// Bool returns true or false with equal probability.
func Bool(r *rand.Rand) bool { return r.Uint64()&1 == 1 }

// Int64 returns an int64 in [lo, hi], both inclusive, biased to the values
// that find boundary defects: lo and hi (1 % each), a value at most 16 from
// either bound (20 %), zero or a value at most 4 from it when the range holds
// zero (5 %), a simple proportion of the range (1/2, 1/3, 1/4, 1/10, 2/3, 3/4;
// 10 %), a random bit pattern of random magnitude folded into the range
// (10 %), and a uniform value otherwise. It panics when lo > hi.
func Int64(r *rand.Rand, lo, hi int64) int64 {
	v, _ := int64Cat(r, lo, hi)
	return v
}

// int64Cat is [Int64] reporting the category drawn.
func int64Cat(r *rand.Rand, lo, hi int64) (int64, category) {
	if lo > hi {
		panic("randgen: Int64 with lo > hi")
	}
	// Offsets from lo are computed in uint64: hi-lo wraps to the exact span
	// for every lo <= hi, and lo+offset wraps back into [lo, hi].
	span := uint64(hi) - uint64(lo) //nolint:gosec // G115: two's-complement reinterpretation; the wrapped difference is the exact span for lo <= hi
	c := pickCategory(r, &intWeights)
	var off uint64
	switch c {
	case catZero:
		if lo > 0 || hi < 0 {
			off = uniformOffset(r, span)
			break
		}
		z := max(lo, min(hi, int64(r.IntN(9))-4))
		off = uint64(z) - uint64(lo) //nolint:gosec // G115: two's-complement reinterpretation; lo <= z, so the wrapped difference is the exact offset
	default:
		off = offsetFor(r, c, span)
	}
	return int64(uint64(lo) + off), c //nolint:gosec // G115: two's-complement wrap of lo+off lands in [lo, hi]
}

// Uint64 returns a uint64 in [lo, hi], both inclusive, with the biases of
// [Int64]; its zero category draws a value at most 4 above zero when lo is 0.
// It panics when lo > hi.
func Uint64(r *rand.Rand, lo, hi uint64) uint64 {
	v, _ := uint64Cat(r, lo, hi)
	return v
}

// uint64Cat is [Uint64] reporting the category drawn.
func uint64Cat(r *rand.Rand, lo, hi uint64) (uint64, category) {
	if lo > hi {
		panic("randgen: Uint64 with lo > hi")
	}
	span := hi - lo
	c := pickCategory(r, &intWeights)
	if c == catZero {
		if lo != 0 {
			return lo + uniformOffset(r, span), c
		}
		return min(hi, r.Uint64N(5)), c
	}
	return lo + offsetFor(r, c, span), c
}

// offsetFor returns the offset from the lower bound, in [0, span], of a value
// of category c (any category but catZero) in a range of span+1 integers.
func offsetFor(r *rand.Rand, c category, span uint64) uint64 {
	switch c {
	case catLeft:
		return 0
	case catRight:
		return span
	case catNearEnds:
		k := min(span, 1+r.Uint64N(maxNearSteps))
		if Bool(r) {
			return k
		}
		return span - k
	case catProportion:
		p := proportions[r.IntN(len(proportions))]
		return span/p[1]*p[0] + span%p[1]*p[0]/p[1]
	case catBits:
		b := r.Uint64() >> r.UintN(64)
		if span == math.MaxUint64 {
			return b
		}
		return b % (span + 1)
	default:
		return uniformOffset(r, span)
	}
}

// uniformOffset returns a uniform offset in [0, span].
func uniformOffset(r *rand.Rand, span uint64) uint64 {
	if span == math.MaxUint64 {
		return r.Uint64()
	}
	return r.Uint64N(span + 1)
}

// Float64 returns a float64 in [lo, hi], both inclusive, biased like [Int64]:
// lo and hi (1 % each); a value at most 16 ULPs from either bound (20 %);
// ±0 or a subnormal of magnitude at most 4 ULPs when the range holds zero
// (5 %); a simple or dyadic proportion of the range (10 %); a value uniform in
// the IEEE-754 representation, which is log-uniform in magnitude (10 %); a
// special value in the range (5 %): ±Inf, ±0, ±math.SmallestNonzeroFloat64,
// the largest subnormal, the smallest normal, ±math.MaxFloat64, ±1, 0.5 and
// the successor of 1; and a uniform value otherwise. lo and hi may be
// infinite; NaN is produced, by the special category, only for the full range
// lo = -Inf, hi = +Inf, the one range that holds every float64. It panics when
// lo > hi or either bound is NaN.
func Float64(r *rand.Rand, lo, hi float64) float64 {
	v, _ := float64Cat(r, lo, hi)
	return v
}

// float64Cat is [Float64] reporting the category drawn.
func float64Cat(r *rand.Rand, lo, hi float64) (float64, category) {
	if math.IsNaN(lo) || math.IsNaN(hi) || lo > hi {
		panic("randgen: Float64 with lo > hi or a NaN bound")
	}
	c := pickCategory(r, &floatWeights)
	if lo == hi {
		return lo, c
	}
	switch c {
	case catLeft:
		return lo, c
	case catRight:
		return hi, c
	case catNearEnds:
		k := 1 + r.Uint64N(maxNearSteps)
		if Bool(r) {
			return fromOrdered(min(toOrdered(lo)+k, toOrdered(hi))), c
		}
		return fromOrdered(max(toOrdered(hi)-k, toOrdered(lo))), c
	case catZero:
		if lo <= 0 && hi >= 0 {
			z := float64(r.IntN(5)) * math.SmallestNonzeroFloat64
			if Bool(r) {
				z = -z
			}
			return clampFloat(z, lo, hi), c
		}
	case catProportion:
		var p float64
		if Bool(r) {
			q := proportions[r.IntN(len(proportions))]
			p = float64(q[0]) / float64(q[1])
		} else {
			n := 1 + r.IntN(8)
			p = float64(1+r.IntN(1<<n-1)) / float64(int(1)<<n)
		}
		return clampFloat(lerp(finite(lo), finite(hi), p), lo, hi), c
	case catBits:
		a, b := toOrdered(lo), toOrdered(hi)
		return fromOrdered(a + uniformOffset(r, b-a)), c
	case catSpecial:
		if v, ok := specialIn(r, lo, hi); ok {
			return v, c
		}
	}
	return clampFloat(lerp(finite(lo), finite(hi), r.Float64()), lo, hi), c
}

// floatSpecials are the candidates of catSpecial (NaN is added for the full
// range only).
var floatSpecials = [...]float64{
	math.Inf(-1), math.Inf(1), 0, math.Copysign(0, -1),
	math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64,
	0x1p-1022 - 0x1p-1074, // largest subnormal
	0x1p-1022,             // smallest normal
	math.MaxFloat64, -math.MaxFloat64,
	1, -1, 0.5, 1 + 0x1p-52,
}

// specialIn returns a uniformly chosen special value in [lo, hi], NaN being
// one of them for the full range; ok is false when none lies in the range.
func specialIn(r *rand.Rand, lo, hi float64) (float64, bool) {
	var in [len(floatSpecials) + 1]float64
	n := 0
	for _, s := range floatSpecials {
		if s >= lo && s <= hi {
			in[n] = s
			n++
		}
	}
	if math.IsInf(lo, -1) && math.IsInf(hi, 1) {
		in[n] = math.NaN()
		n++
	}
	if n == 0 {
		return 0, false
	}
	return in[r.IntN(n)], true
}

// toOrdered maps a non-NaN float64 to a uint64 whose unsigned order is the
// float order, -0 sorting just below +0; fromOrdered inverts it.
func toOrdered(f float64) uint64 {
	b := math.Float64bits(f)
	if b>>63 == 1 {
		return ^b
	}
	return b | 1<<63
}

// fromOrdered inverts [toOrdered].
func fromOrdered(u uint64) float64 {
	if u>>63 == 1 {
		return math.Float64frombits(u &^ (1 << 63))
	}
	return math.Float64frombits(^u)
}

// finite clamps ±Inf to ±math.MaxFloat64.
func finite(f float64) float64 { return max(-math.MaxFloat64, min(math.MaxFloat64, f)) }

// lerp returns lo + (hi-lo)*p for finite lo <= hi and p in [0, 1] without
// overflowing when hi-lo exceeds math.MaxFloat64.
func lerp(lo, hi, p float64) float64 {
	if d := hi - lo; !math.IsInf(d, 0) {
		return lo + d*p
	}
	return lo*(1-p) + hi*p
}

// clampFloat clamps f into [lo, hi].
func clampFloat(f, lo, hi float64) float64 { return max(lo, min(hi, f)) }
