package stats

import (
	"math"
	"math/big"
	"slices"
)

// Summary describes the dispersion of a set of repeated values, such as the
// throughput of one task over several rounds or processes.
//
// N, Min, Max, Mean, Median, Variance and StdDev are exported fields filled by
// Summarize. Every statistic is computed in exact arithmetic and rounded
// once, to the float64 nearest to its exact value: the sum and the sum of
// squares are accumulated without rounding, so Mean is the correctly rounded
// Σx/N, Variance the correctly rounded sample variance (divisor N-1, 0 when
// N < 2), and Median and Quantile the correctly rounded interpolation of
// exact order statistics. StdDev is the square root of the exact variance,
// computed with 256 bits of precision and rounded to float64. A set holding a
// NaN or an infinity has no exact sum: Mean, Variance and StdDev are then NaN.
//
// A Summary is immutable after Summarize returns and is safe for concurrent
// reads.
type Summary struct {
	N        int
	Min      float64
	Max      float64
	Mean     float64
	Median   float64
	Variance float64
	StdDev   float64

	sorted []float64
}

// Summarize computes the Summary of xs. xs is not modified; the summary keeps
// its own sorted copy for Quantile. An empty xs yields the zero Summary.
func Summarize(xs []float64) Summary {
	if len(xs) == 0 {
		return Summary{}
	}
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	s := Summary{N: len(xs), Min: sorted[0], Max: sorted[len(sorted)-1], sorted: sorted}
	s.Mean, s.Variance, s.StdDev = moments(xs)
	s.Median = s.Quantile(0.5)
	return s
}

// moments returns the correctly rounded mean, sample variance and standard
// deviation of xs (non-empty).
func moments(xs []float64) (mean, variance, stddev float64) {
	sum := exactSum{off: 1126}   // a finite float64 is m·2^e with e ≥ -1126
	sumSq := exactSum{off: 2252} // and its square m²·2^(2e)
	var m, m2 big.Int
	for _, x := range xs {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return math.NaN(), math.NaN(), math.NaN()
		}
		if x == 0 {
			continue
		}
		mi, e := decompose(x)
		m.SetInt64(mi)
		sum.add(&m, e)
		m2.Mul(&m, &m)
		sumSq.add(&m2, 2*e)
	}
	n := big.NewRat(int64(len(xs)), 1)
	sx := sum.rat()
	mean = ratFloat(new(big.Rat).Quo(sx, n))
	if len(xs) < 2 {
		return mean, 0, 0
	}
	// Variance = (N·Σx² − (Σx)²) / (N·(N−1)), exactly.
	v := new(big.Rat).Mul(n, sumSq.rat())
	v.Sub(v, new(big.Rat).Mul(sx, sx))
	v.Quo(v, new(big.Rat).Mul(n, big.NewRat(int64(len(xs)-1), 1)))
	variance = ratFloat(v)
	sd := new(big.Float).SetPrec(256).SetRat(v)
	sd.Sqrt(sd)
	stddev, _ = sd.Float64()
	return mean, variance, stddev
}

// Quantile returns the q-quantile of the summarised values by linear
// interpolation between order statistics (Hyndman and Fan definition 7, the
// default of R and NumPy): position h = (N-1)·q in the sorted values, q
// taken as the shortest decimal that denotes it (0.9 means 9/10),
// interpolated in exact arithmetic and rounded once to the nearest float64.
// q is clamped to [0, 1]. The zero Summary returns 0.
func (s *Summary) Quantile(q float64) float64 {
	n := len(s.sorted)
	if n == 0 {
		return 0
	}
	q = min(max(q, 0), 1)
	h := new(big.Rat).Mul(big.NewRat(int64(n-1), 1), RatOf(q)) // q as the decimal it is written as
	lo := new(big.Int).Quo(h.Num(), h.Denom())                 // floor: h ≥ 0
	i := int(lo.Int64())
	if i >= n-1 {
		return s.sorted[n-1]
	}
	frac := new(big.Rat).Sub(h, new(big.Rat).SetInt(lo))
	if frac.Sign() == 0 {
		return s.sorted[i]
	}
	a, b := s.sorted[i], s.sorted[i+1]
	if math.IsInf(a, 0) || math.IsInf(b, 0) || math.IsNaN(a) || math.IsNaN(b) {
		f, _ := frac.Float64()
		return a + f*(b-a)
	}
	ra, rb := new(big.Rat).SetFloat64(a), new(big.Rat).SetFloat64(b)
	v := new(big.Rat).Sub(rb, ra)
	v.Mul(v, frac)
	v.Add(v, ra)
	return ratFloat(v)
}
