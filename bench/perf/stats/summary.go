package stats

import (
	"math"
	"slices"
)

// Summary describes the dispersion of a set of repeated values, such as the
// throughput of one task over several rounds or processes.
//
// N, Min, Max, Mean, Median, Variance and StdDev are exported fields filled by
// Summarize. Mean and Variance use Welford's algorithm; Variance and StdDev are
// the sample statistics (divisor N-1), and are 0 when N < 2. Median and
// Quantile are exact.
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

	var mean, m2 float64
	for i, x := range xs {
		d := x - mean
		mean += d / float64(i+1)
		m2 += d * (x - mean)
	}
	s := Summary{
		N:      len(xs),
		Min:    sorted[0],
		Max:    sorted[len(sorted)-1],
		Mean:   mean,
		sorted: sorted,
	}
	if s.N > 1 {
		s.Variance = m2 / float64(s.N-1)
		s.StdDev = math.Sqrt(s.Variance)
	}
	s.Median = s.Quantile(0.5)
	return s
}

// Quantile returns the exact q-quantile of the summarised values by linear
// interpolation between order statistics (Hyndman and Fan definition 7, the
// default of R and NumPy): position h = (N-1)·q in the sorted values. q is
// clamped to [0, 1]. The zero Summary returns 0.
func (s *Summary) Quantile(q float64) float64 {
	n := len(s.sorted)
	if n == 0 {
		return 0
	}
	q = min(max(q, 0), 1)
	h := float64(n-1) * q
	lo := int(math.Floor(h))
	if lo >= n-1 {
		return s.sorted[n-1]
	}
	frac := h - float64(lo)
	return s.sorted[lo] + frac*(s.sorted[lo+1]-s.sorted[lo])
}
