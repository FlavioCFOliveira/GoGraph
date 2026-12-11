package stats

import (
	"math/bits"
	"slices"
)

// Samples is the exact set of latency values of one measured execution, in
// nanoseconds: every recorded value is kept, so Count, Min, Max, Sum, Mean
// and every quantile are exact, never estimated (audit D8 of rmp #3284).
//
// The set is unordered: Quantile and Values sort the values in place, so
// Values returns them in ascending order. Record and Merge append and may
// allocate when the backing array grows; Grow reserves room in advance and
// Reset empties the set keeping its capacity, so a reused Samples allocates
// only while it grows beyond its largest earlier size.
//
// The zero value is an empty set ready to use. A Samples is not safe for
// concurrent use: the engine keeps one per worker and merges them after the
// workers join.
type Samples struct {
	v      []int64
	sum    int64
	min    int64
	max    int64
	sorted bool
}

// Record adds one value. A negative value is recorded as 0.
func (s *Samples) Record(ns int64) {
	ns = max(ns, 0)
	if len(s.v) == 0 || ns < s.min {
		s.min = ns
	}
	s.max = max(s.max, ns)
	s.sum += ns
	s.v = append(s.v, ns)
	s.sorted = false
}

// Merge adds every value of o to s. o is not modified.
func (s *Samples) Merge(o *Samples) {
	if o == nil || len(o.v) == 0 {
		return
	}
	if len(s.v) == 0 || o.min < s.min {
		s.min = o.min
	}
	s.max = max(s.max, o.max)
	s.sum += o.sum
	s.v = append(s.v, o.v...)
	s.sorted = false
}

// Grow reserves room for n more values.
func (s *Samples) Grow(n int) { s.v = slices.Grow(s.v, n) }

// Reset empties the set, keeping its capacity.
func (s *Samples) Reset() { *s = Samples{v: s.v[:0]} }

// Clone returns an independent copy of s.
func (s *Samples) Clone() *Samples {
	c := *s
	c.v = slices.Clone(s.v)
	return &c
}

// Count returns the number of values.
func (s *Samples) Count() uint64 { return uint64(len(s.v)) }

// Min returns the smallest value, or 0 when the set is empty.
func (s *Samples) Min() int64 { return s.min }

// Max returns the largest value, or 0 when the set is empty.
func (s *Samples) Max() int64 { return s.max }

// Sum returns the exact sum of the values.
func (s *Samples) Sum() int64 { return s.sum }

// Mean returns Sum/Count, or 0 when the set is empty.
func (s *Samples) Mean() float64 {
	if len(s.v) == 0 {
		return 0
	}
	return float64(s.sum) / float64(len(s.v))
}

// Values returns the values in ascending order. The slice aliases s: it is
// valid until s changes.
func (s *Samples) Values() []int64 {
	s.sort()
	return s.v
}

func (s *Samples) sort() {
	if !s.sorted {
		slices.Sort(s.v)
		s.sorted = true
	}
}

// Rank returns the value of nearest rank ceil(num·Count/den), computed in
// exact integer arithmetic: the smallest value v such that at least num/den
// of the values are at most v. num must not exceed den and den must be
// positive; num = 0 returns Min. An empty set returns 0.
func (s *Samples) Rank(num, den uint64) int64 {
	n := uint64(len(s.v))
	if n == 0 {
		return 0
	}
	hi, lo := bits.Mul64(num, n)
	q, r := bits.Div64(hi, lo, den) // num ≤ den, so the quotient fits
	if r != 0 {
		q++
	}
	if q == 0 {
		return s.min
	}
	s.sort()
	return s.v[q-1]
}

// FromValues rebuilds a set from its values (any order).
func FromValues(vals []int64) *Samples {
	s := &Samples{}
	s.Grow(len(vals))
	for _, v := range vals {
		s.Record(v)
	}
	return s
}

// P50 returns the exact median (nearest rank ceil(Count/2)).
func (s *Samples) P50() int64 { return s.Rank(1, 2) }

// P99 returns the exact 99th percentile (nearest rank ceil(0.99·Count)).
func (s *Samples) P99() int64 { return s.Rank(99, 100) }

// P999 returns the exact 99.9th percentile (nearest rank ceil(0.999·Count)).
func (s *Samples) P999() int64 { return s.Rank(999, 1000) }
