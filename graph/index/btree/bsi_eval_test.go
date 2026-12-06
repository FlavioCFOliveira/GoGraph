package btree_test

// bsi_eval_test.go — evaluation harness for rmp #3043: a bit-sliced index
// (roaring64.BSI, github.com/RoaringBitmap/roaring/v2, Apache-2.0) as an
// alternative to the B+ tree for integer range predicates and sum/min/max over a
// label bitmap. Test-only; it changes no production code.

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
)

// bsiEvalData is one randomised integer column indexed both ways.
type bsiEvalData struct {
	values []int64 // values[node]; the dense property column the btree path reads
	tree   *btree.Index[int64]
	bsi    *roaring64.BSI
	label  *roaring64.Bitmap
}

func newBSIEvalData(tb testing.TB, n int, lo, hi int64, labelPct int, seed uint64) *bsiEvalData {
	tb.Helper()
	r := rand.New(rand.NewPCG(seed, ^seed)) //nolint:gosec // deterministic test RNG
	d := &bsiEvalData{
		values: make([]int64, n),
		tree:   btree.New[int64](),
		bsi:    roaring64.NewBSI(hi, lo),
		label:  roaring64.New(),
	}
	nodes := make([]graph.NodeID, n)
	for i := range n {
		v := lo + r.Int64N(hi-lo+1)
		d.values[i] = v
		nodes[i] = graph.NodeID(i)
		d.bsi.SetValue(uint64(i), v)
		if r.IntN(100) < labelPct {
			d.label.Add(uint64(i))
		}
	}
	if err := d.tree.BulkLoad(d.values, nodes); err != nil {
		tb.Fatalf("BulkLoad: %v", err)
	}
	return d
}

// btreeRangeLabel is the current path: B+ tree range, intersected with the label.
func (d *bsiEvalData) btreeRangeLabel(lo, hi int64) *roaring64.Bitmap {
	bm := d.tree.Range(lo, hi)
	bm.And(d.label)
	return bm
}

// scalarAgg is the current aggregate path: fetch each node's value from the
// column and accumulate it (the shape of the sum/min/max column kernels).
func (d *bsiEvalData) scalarAgg(set *roaring64.Bitmap) (sum, mn, mx int64, n uint64) {
	mn, mx = math.MaxInt64, math.MinInt64
	it := set.Iterator()
	for it.HasNext() {
		v := d.values[it.Next()]
		sum += v
		mn = min(mn, v)
		mx = max(mx, v)
		n++
	}
	return sum, mn, mx, n
}

// TestBSIEval_DifferentialVsBTree proves, over randomised data with negative
// values, that the BSI answers range, range-AND-label, sum, min and max exactly as
// the btree path does.
func TestBSIEval_DifferentialVsBTree(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 4; seed++ {
		d := newBSIEvalData(t, 4096, -5000, 5000, 40, seed)
		r := rand.New(rand.NewPCG(seed, seed*7)) //nolint:gosec // deterministic test RNG
		for range 64 {
			a, b := -5200+r.Int64N(10400), -5200+r.Int64N(10400)
			lo, hi := min(a, b), max(a, b)

			want := d.tree.Range(lo, hi)
			got := d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, nil)
			if !want.Equals(got) {
				t.Fatalf("seed %d range [%d,%d]: btree %d ids, bsi %d ids", seed, lo, hi, want.GetCardinality(), got.GetCardinality())
			}
			wantL := d.btreeRangeLabel(lo, hi)
			gotL := d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, d.label)
			if !wantL.Equals(gotL) {
				t.Fatalf("seed %d range∩label [%d,%d] differs", seed, lo, hi)
			}
			if wantL.IsEmpty() {
				continue // BSI min/max on an empty set returns a sentinel, not NULL
			}
			ws, wmn, wmx, wn := d.scalarAgg(wantL)
			gs, gn := d.bsi.Sum(gotL)
			gmn := d.bsi.MinMax(1, roaring64.MIN, gotL)
			gmx := d.bsi.MinMax(1, roaring64.MAX, gotL)
			if ws != gs || wn != gn || wmn != gmn || wmx != gmx {
				t.Fatalf("seed %d agg [%d,%d]: scalar (sum %d n %d min %d max %d) bsi (sum %d n %d min %d max %d)",
					seed, lo, hi, ws, wn, wmn, wmx, gs, gn, gmn, gmx)
			}
		}
	}
}

// BenchmarkBSIEval is the #3043 A/B: impl=btree is the current path, impl=bsi
// the bit-sliced index, over 1<<20 nodes, uniform values in [0, 1<<20), and a
// 50% label. Compare with `benchstat -col /impl`.
func BenchmarkBSIEval(b *testing.B) {
	const n = 1 << 20
	d := newBSIEvalData(b, n, 0, n-1, 50, 3043)
	sel := func(pct int64) (int64, int64) { return n / 4, n/4 + n*pct/100 - 1 }
	var sink int64
	type impl struct {
		name string
		fn   func()
	}
	ops := []struct {
		name  string
		impls []impl
	}{
		{"range_1pct", []impl{
			{"btree", func() { lo, hi := sel(1); sink += int64(d.tree.Range(lo, hi).GetCardinality()) }},
			{"bsi", func() {
				lo, hi := sel(1)
				sink += int64(d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, nil).GetCardinality())
			}},
		}},
		{"range_10pct", []impl{
			{"btree", func() { lo, hi := sel(10); sink += int64(d.tree.Range(lo, hi).GetCardinality()) }},
			{"bsi", func() {
				lo, hi := sel(10)
				sink += int64(d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, nil).GetCardinality())
			}},
		}},
		{"range_label_10pct", []impl{
			{"btree", func() { lo, hi := sel(10); sink += int64(d.btreeRangeLabel(lo, hi).GetCardinality()) }},
			{"bsi", func() {
				lo, hi := sel(10)
				sink += int64(d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, d.label).GetCardinality())
			}},
		}},
		{"sum_range_label_10pct", []impl{
			{"btree", func() { lo, hi := sel(10); s, _, _, _ := d.scalarAgg(d.btreeRangeLabel(lo, hi)); sink += s }},
			{"bsi", func() {
				lo, hi := sel(10)
				s, _ := d.bsi.Sum(d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, d.label))
				sink += s
			}},
		}},
		{"minmax_range_label_10pct", []impl{
			{"btree", func() { lo, hi := sel(10); _, mn, mx, _ := d.scalarAgg(d.btreeRangeLabel(lo, hi)); sink += mn + mx }},
			{"bsi", func() {
				lo, hi := sel(10)
				f := d.bsi.CompareValue(1, roaring64.RANGE, lo, hi, d.label)
				sink += d.bsi.MinMax(1, roaring64.MIN, f) + d.bsi.MinMax(1, roaring64.MAX, f)
			}},
		}},
		{"sum_label", []impl{
			{"btree", func() { s, _, _, _ := d.scalarAgg(d.label); sink += s }},
			{"bsi", func() { s, _ := d.bsi.Sum(d.label); sink += s }},
		}},
		{"minmax_label", []impl{
			{"btree", func() { _, mn, mx, _ := d.scalarAgg(d.label); sink += mn + mx }},
			{"bsi", func() { sink += d.bsi.MinMax(1, roaring64.MIN, d.label) + d.bsi.MinMax(1, roaring64.MAX, d.label) }},
		}},
	}
	for _, op := range ops {
		for _, im := range op.impls {
			b.Run("op="+op.name+"/impl="+im.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					im.fn()
				}
			})
		}
	}
	if sink == math.MinInt64 {
		b.Log(sink)
	}
}
