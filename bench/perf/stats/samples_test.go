package stats

import (
	"slices"
	"testing"
)

// TestSamplesAreExact pins audit D8 of rmp #3284: every statistic of a
// sample set is exact, the quantiles being the nearest-rank values of the
// complete set computed in integer arithmetic; the audit's worst case of
// the histogram (p50 of ten values off by up to 0.78 %) reads exactly.
func TestSamplesAreExact(t *testing.T) {
	t.Parallel()
	vals := []int64{60011624, 15000500, 35006000, 20001000, 25001500, 30002000, 40000000, 45000000, 50000000, 55000000}
	s := FromValues(vals)
	if s.P50() != 35006000 || s.P99() != 60011624 || s.P999() != 60011624 || s.Min() != 15000500 || s.Max() != 60011624 {
		t.Fatalf("p50 %d p99 %d p999 %d min %d max %d", s.P50(), s.P99(), s.P999(), s.Min(), s.Max())
	}
	var sum int64
	for _, v := range vals {
		sum += v
	}
	if s.Sum() != sum || s.Count() != 10 || s.Mean() != float64(sum)/10 {
		t.Fatalf("sum %d count %d mean %v", s.Sum(), s.Count(), s.Mean())
	}
	// Nearest rank ceil(q·n) on 1..n for every n up to 2000 and the three
	// printed quantiles.
	for n := int64(1); n <= 2000; n++ {
		var u Samples
		for i := n; i >= 1; i-- {
			u.Record(i)
		}
		for _, q := range [][2]int64{{1, 2}, {99, 100}, {999, 1000}} {
			want := (q[0]*n + q[1] - 1) / q[1]
			if got := u.Rank(uint64(q[0]), uint64(q[1])); got != want {
				t.Fatalf("n=%d rank %d/%d = %d, want %d", n, q[0], q[1], got, want)
			}
		}
	}
}

// TestSamplesMergeResetAndClone: merging equals recording every value,
// Reset keeps capacity, Clone is independent, negative values record as 0.
func TestSamplesMergeResetAndClone(t *testing.T) {
	t.Parallel()
	a, b := FromValues([]int64{5, 1, 9}), FromValues([]int64{7, -3})
	a.Merge(b)
	if !slices.Equal(a.Values(), []int64{0, 1, 5, 7, 9}) || a.Min() != 0 || a.Sum() != 22 {
		t.Fatalf("merged %v min %d sum %d", a.Values(), a.Min(), a.Sum())
	}
	c := a.Clone()
	c.Record(100)
	if a.Count() != 5 || c.Count() != 6 || c.Max() != 100 || a.Max() != 9 {
		t.Fatalf("clone shares state: a %v c %v", a.Values(), c.Values())
	}
	capBefore := cap(a.v)
	a.Reset()
	if a.Count() != 0 || a.Sum() != 0 || a.Max() != 0 || a.P50() != 0 || cap(a.v) != capBefore {
		t.Fatalf("reset: count %d sum %d max %d cap %d (was %d)", a.Count(), a.Sum(), a.Max(), cap(a.v), capBefore)
	}
	a.Record(4)
	if a.Min() != 4 || a.Max() != 4 || a.Rank(0, 1) != 4 {
		t.Fatalf("after reset: min %d max %d", a.Min(), a.Max())
	}
}
