package indexconf

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// HLLEstimator is the surface of a distinct-value estimator (stats.HLL).
type HLLEstimator interface {
	Insert(hash uint64)
	Estimate() float64
}

// HistogramEstimator is the surface of an equi-depth histogram
// (stats.Histogram) over int64 values.
type HistogramEstimator interface {
	Selectivity(bound int64, op stats.Op, cmp func(a, b int64) int) float64
	Total() int64
	Buckets() int
	BucketError() float64
}

// MCVLister is the surface of a most-common-values list (stats.MCVList)
// over int64 values.
type MCVLister interface {
	Entries() []stats.MCVEntry[int64]
	Len() int
	Lookup(hash uint64, value int64, eq func(a, b int64) bool) (int64, bool)
}

// StatsFactory builds the planner statistics under test. Each field is the
// stats package function of the same role instantiated at int64.
type StatsFactory struct {
	NewHLL         func() HLLEstimator
	BuildHistogram func(values []int64, freqs []int64, b int, isHeavy func(int64) bool) HistogramEstimator
	BuildTopK      func(all []stats.MCVEntry[int64], k int) MCVLister
	AppendBundle   func(dst []byte, s *stats.Stats[int64], conv stats.ValueConverter[int64]) ([]byte, error)
	DecodeBundle   func(src []byte, conv stats.ValueConverter[int64]) (*stats.Stats[int64], error)
}

// hllRegisters is m, the register count stats.HLL documents (2^12).
const hllRegisters = 4096

// hllBound is the relative error bound the suite allows the HLL estimate:
// five times the relative standard error 1.04/√m that the stats package
// documentation states. The documentation states a standard error, not a
// deterministic bound: three of them, which task #3650 fixed, are passed by a
// correct estimate once in some 370 checks, and five once in some two million.
const hllBound = 5 * 1.04 / 64 // √hllRegisters = 64

// RunStats runs the planner-statistics contract: the HLL distinct estimate
// lies within hllBound of the true count over sparse and dense
// cardinalities and ignores repeated hashes; histogram bucket counts sum to
// the row count and every selectivity lies within the documented 1/B of the
// exact fraction; the MCV list holds exactly the top-k values with their exact
// counts; and a statistics bundle round-trips while truncated or padded
// bundles are refused with stats.ErrBundleCorrupt.
func RunStats(t *testing.T, f StatsFactory) {
	t.Helper()
	t.Run("hll", func(t *testing.T) {
		env := testfw.Begin(t)
		if err := checkHLL(env.Rand(), f.NewHLL); err != nil {
			t.Fatalf("indexconf: %v", err)
		}
	})
	t.Run("histogram", func(t *testing.T) {
		env := testfw.Begin(t)
		r := env.Rand()
		for range testfw.AtLeast(r, 20) {
			vals, freqs := column(r)
			b := testfw.Pick(r, []int{4, 16, 256})
			if err := checkHistogram(r, f.BuildHistogram, vals, freqs, b); err != nil {
				t.Fatalf("indexconf: histogram over %d distinct values, B = %d: %v", len(vals), b, err)
			}
		}
	})
	t.Run("mcv", func(t *testing.T) {
		env := testfw.Begin(t)
		r := env.Rand()
		for range testfw.AtLeast(r, 20) {
			vals, freqs := column(r)
			k := r.IntN(40)
			if err := checkMCV(f.BuildTopK, vals, freqs, k); err != nil {
				t.Fatalf("indexconf: MCV top-%d over %d distinct values: %v", k, len(vals), err)
			}
		}
	})
	t.Run("bundle", func(t *testing.T) {
		env := testfw.Begin(t)
		if err := checkBundle(env.Rand(), f); err != nil {
			t.Fatalf("indexconf: %v", err)
		}
	})
}

// mix is the 64-bit finaliser of MurmurHash3, the equality-consistent hash
// the suite folds for an int64 value.
func mix(v int64) uint64 {
	x := uint64(v) //nolint:gosec // G115: the two's-complement bits of v are the hash input; no value is narrowed
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	return x ^ x>>33
}

func checkHLL(r *rand.Rand, newHLL func() HLLEstimator) error {
	for _, n := range []int{0, 1, 7, 100, 1000, 5000, 20000, 100000} {
		h, again := newHLL(), newHLL()
		seen := make(map[uint64]bool, n)
		for len(seen) < n {
			x := r.Uint64()
			if !seen[x] {
				seen[x] = true
				h.Insert(x)
				again.Insert(x)
				again.Insert(x)
			}
		}
		est := h.Estimate()
		if tol := hllBound*float64(n) + 0.5; math.Abs(est-float64(n)) > tol {
			return fmt.Errorf("HLL estimate of %d distinct hashes = %.2f, error %.4f%% beyond the bound 3·1.04/√%d = %.4f%%", n, est, 100*math.Abs(est-float64(n))/max(float64(n), 1), hllRegisters, 100*hllBound)
		}
		if e2 := again.Estimate(); e2 != est {
			return fmt.Errorf("HLL estimate of %d distinct hashes each inserted twice = %.4f, want %.4f (inserted once)", n, e2, est)
		}
	}
	return nil
}

// column draws the distinct sorted values of a column and their row counts,
// a few of them heavy.
func column(r *rand.Rand) ([]int64, []int64) {
	n := 1 + r.IntN(400)
	set := map[int64]bool{}
	for len(set) < n {
		set[r.Int64N(2000)-1000] = true
	}
	vals := make([]int64, 0, n)
	for v := range set {
		vals = append(vals, v)
	}
	slices.Sort(vals)
	freqs := make([]int64, n)
	for i := range freqs {
		freqs[i] = 1 + r.Int64N(4)
		if testfw.Rarely(r) {
			freqs[i] += r.Int64N(500)
		}
	}
	return vals, freqs
}

func checkHistogram(r *rand.Rand, build func([]int64, []int64, int, func(int64) bool) HistogramEstimator, vals, freqs []int64, b int) error {
	var total int64
	for _, f := range freqs {
		total += f
	}
	heavy := map[int64]bool{}
	for i, f := range freqs {
		if f > total/int64(b) && r.IntN(2) == 0 {
			heavy[vals[i]] = true
		}
	}
	h := build(vals, freqs, b, func(v int64) bool { return heavy[v] })
	if h.Total() != total {
		return fmt.Errorf("Total() = %d, want %d (the bucket counts must sum to the row count)", h.Total(), total)
	}
	if h.Buckets() < 1 {
		return fmt.Errorf("Buckets() = %d for %d rows", h.Buckets(), total)
	}
	if got, want := h.BucketError(), 1/float64(b); got != want {
		return fmt.Errorf("BucketError() = %v, want 1/B = %v", got, want)
	}
	c := cmp.Compare[int64]
	if s := h.Selectivity(vals[len(vals)-1]+1, stats.OpLe, c); s != 1 {
		return fmt.Errorf("Selectivity(above the maximum, <=) = %v, want exactly 1 (all bucket counts)", s)
	}
	bounds := append(slices.Clone(vals), vals[0]-1, vals[len(vals)-1]+1)
	for range 32 {
		bound := testfw.Pick(r, bounds)
		if r.IntN(2) == 0 {
			bound++
		}
		var lt, eq int64
		for i, v := range vals {
			switch {
			case v < bound:
				lt += freqs[i]
			case v == bound:
				eq += freqs[i]
			}
		}
		exact := map[stats.Op]int64{stats.OpLt: lt, stats.OpLe: lt + eq, stats.OpGt: total - lt - eq, stats.OpGe: total - lt}
		for _, op := range []stats.Op{stats.OpLt, stats.OpLe, stats.OpGt, stats.OpGe} {
			want := float64(exact[op]) / float64(total)
			got := h.Selectivity(bound, op, c)
			if math.Abs(got-want) > h.BucketError()+1e-12 {
				return fmt.Errorf("Selectivity(%d, op %d) = %.6f, exact %.6f: error %.6f beyond the documented 1/B = %.6f", bound, op, got, want, math.Abs(got-want), h.BucketError())
			}
		}
	}
	return nil
}

func checkMCV(build func([]stats.MCVEntry[int64], int) MCVLister, vals, freqs []int64, k int) error {
	all := make([]stats.MCVEntry[int64], len(vals))
	for i, v := range vals {
		all[i] = stats.MCVEntry[int64]{Value: v, Hash: mix(v), Count: freqs[i]}
	}
	want := slices.Clone(all)
	slices.SortFunc(want, func(a, b stats.MCVEntry[int64]) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Hash, b.Hash))
	})
	want = want[:min(k, len(want))]
	l := build(slices.Clone(all), k)
	if l.Len() != len(want) || !slices.Equal(l.Entries(), want) {
		return fmt.Errorf("Entries() = %v (Len %d), want the exact top-%d %v", l.Entries(), l.Len(), k, want)
	}
	eq := func(a, b int64) bool { return a == b }
	kept := map[int64]bool{}
	for _, e := range want {
		kept[e.Value] = true
		if n, ok := l.Lookup(e.Hash, e.Value, eq); !ok || n != e.Count {
			return fmt.Errorf("Lookup(%d) = (%d, %v), want (%d, true)", e.Value, n, ok, e.Count)
		}
	}
	for _, e := range all {
		if !kept[e.Value] {
			if n, ok := l.Lookup(e.Hash, e.Value, eq); ok {
				return fmt.Errorf("Lookup(%d) = (%d, true) for a value outside the top-%d, want ok=false", e.Value, n, k)
			}
		}
	}
	return nil
}

// int64Conv converts int64 statistic values to and from property values.
type int64Conv struct{}

func (int64Conv) ToProperty(v int64) (value.PropertyValue, bool) { return value.Int64Value(v), true }

func (int64Conv) FromProperty(pv value.PropertyValue) int64 {
	i, _ := pv.Int64()
	return i
}

func checkBundle(r *rand.Rand, f StatsFactory) error {
	vals, freqs := column(r)
	hll := stats.NewHLL()
	all := make([]stats.MCVEntry[int64], len(vals))
	var total int64
	for i, v := range vals {
		hll.Insert(mix(v))
		all[i] = stats.MCVEntry[int64]{Value: v, Hash: mix(v), Count: freqs[i]}
		total += freqs[i]
	}
	const b = 16
	s := stats.NewStats(stats.Input[int64]{
		NDV: hll, MCV: stats.BuildTopK(all, 8),
		Histograms: map[stats.Domain]*stats.Histogram[int64]{0: stats.BuildEquiDepth(vals, freqs, b, nil)},
		Generation: r.Uint64N(1 << 40), LabelCount: total, Buckets: b,
	})
	for range r.IntN(5) {
		s.RecordWrite()
	}
	s.RecordDelete()
	enc, err := f.AppendBundle(nil, s, int64Conv{})
	if err != nil {
		return fmt.Errorf("AppendBundle: %w", err)
	}
	got, err := f.DecodeBundle(enc, int64Conv{})
	if err != nil {
		return fmt.Errorf("DecodeBundle of a valid bundle: %w", err)
	}
	if err := sameStats(s, got); err != nil {
		return fmt.Errorf("bundle round trip: %w", err)
	}
	bad := [][]byte{nil, append(slices.Clone(enc), 0)}
	for range 3 {
		bad = append(bad, enc[:r.IntN(len(enc))])
	}
	for _, x := range bad {
		if _, err := f.DecodeBundle(x, int64Conv{}); !errors.Is(err, stats.ErrBundleCorrupt) {
			return fmt.Errorf("DecodeBundle of a %d-byte damaged form of a %d-byte bundle: error %s, want stats.ErrBundleCorrupt", len(x), len(enc), errString(err))
		}
	}
	return nil
}

// sameStats compares every observable of two statistics.
func sameStats(a, b *stats.Stats[int64]) error {
	switch {
	case a.NDV.Estimate() != b.NDV.Estimate():
		return fmt.Errorf("NDV estimate %v, want %v", b.NDV.Estimate(), a.NDV.Estimate())
	case !slices.Equal(a.MCV.Entries(), b.MCV.Entries()):
		return fmt.Errorf("MCV %v, want %v", b.MCV.Entries(), a.MCV.Entries())
	case a.Generation() != b.Generation() || a.LabelCount() != b.LabelCount() || a.Buckets() != b.Buckets():
		return fmt.Errorf("stamps (gen %d, N0 %d, B %d), want (%d, %d, %d)", b.Generation(), b.LabelCount(), b.Buckets(), a.Generation(), a.LabelCount(), a.Buckets())
	case a.Delta() != b.Delta() || a.Deletes() != b.Deletes():
		return fmt.Errorf("counters (Δ %d, deletes %d), want (%d, %d)", b.Delta(), b.Deletes(), a.Delta(), a.Deletes())
	}
	ha, _ := a.Histogram(0)
	hb, ok := b.Histogram(0)
	if !ok || ha.Total() != hb.Total() || ha.Buckets() != hb.Buckets() {
		return fmt.Errorf("histogram missing or differing (present %v)", ok)
	}
	for v := int64(-1001); v <= 1001; v += 7 {
		if x, y := ha.Selectivity(v, stats.OpLe, cmp.Compare[int64]), hb.Selectivity(v, stats.OpLe, cmp.Compare[int64]); x != y {
			return fmt.Errorf("histogram Selectivity(%d, <=) %v, want %v", v, y, x)
		}
	}
	return nil
}
