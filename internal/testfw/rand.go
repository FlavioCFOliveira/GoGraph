package testfw

import (
	"math"
	"math/rand/v2"
)

// AtLeast returns a random count in [n*M, n*M + n*M/2], M being the
// multiplier: n*M + r.IntN(n*M/2+1). n must not be negative.
func AtLeast(r *rand.Rand, n int) int {
	m := n * currentConfig().Multiplier
	return m + r.IntN(m/2+1)
}

// Rarely reports true with a small probability that grows with the layer and
// the multiplier: 1 % short and soak, 5 % nightly, scaled by 1+ln(M) and
// capped at 20 %.
func Rarely(r *rand.Rand) bool {
	return r.IntN(100) < rarelyPercent(Layer(), currentConfig().Multiplier)
}

// rarelyPercent is the probability, in percent, that [Rarely] reports true.
func rarelyPercent(l LayerKind, m int) int {
	p := 1
	if l == Nightly {
		p = 5
	}
	p += int(float64(p) * math.Log(float64(m)))
	return min(p, 20)
}

// Usually reports !Rarely(r).
func Usually(r *rand.Rand) bool {
	return !Rarely(r)
}

// IntBetween returns a uniformly random int in [lo, hi], both inclusive.
// lo must not exceed hi.
func IntBetween(r *rand.Rand, lo, hi int) int {
	// hi >= lo, so the wrapped difference converted to uint64 is the exact
	// span even when hi-lo overflows int.
	span := uint64(hi - lo) //nolint:gosec // G115: wrap-around intended, see above
	if span == math.MaxUint64 {
		return int(r.Uint64()) //nolint:gosec // G115: the full int range; every bit pattern is a value
	}
	return lo + int(r.Uint64N(span+1)) //nolint:gosec // G115: two's-complement wrap of lo+offset lands in [lo, hi]
}

// Pick returns a uniformly random element of s, which must not be empty.
func Pick[T any](r *rand.Rand, s []T) T {
	return s[r.IntN(len(s))]
}

// Shuffle permutes s in place, uniformly at random.
func Shuffle[T any](r *rand.Rand, s []T) {
	r.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
}
