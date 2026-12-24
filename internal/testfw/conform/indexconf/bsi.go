package indexconf

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// BSIIndex is the surface of a bit-sliced index the suite reads and drives:
// bsi.Index's own methods plus the reads of its current View, taken with
// a candidate bitmap (nil means every node). BSI adapts a *bsi.Index.
type BSIIndex interface {
	index.StateApplier
	index.ResolvedApplier
	Load(ids []graph.NodeID, states []bsi.State)
	Range(lo, hi float64) *roaring64.Bitmap
	RangeCount(lo, hi float64, budget uint64) (uint64, bool)
	Sum(cand *roaring64.Bitmap) bsi.Sums
	MinMax(cand *roaring64.Bitmap) (lo, hi int64, ok bool)
	Count(cand *roaring64.Bitmap) uint64
	Others(cand *roaring64.Bitmap) *roaring64.Bitmap
	HasOthers(cand *roaring64.Bitmap) bool
	ViewRange(cand *roaring64.Bitmap, lo, hi int64) *roaring64.Bitmap
}

// BSIAdapter adapts a *bsi.Index to BSIIndex: each view read loads the
// index's current View. It is safe for concurrent use, as bsi.Index is.
type BSIAdapter struct{ *bsi.Index }

// BSI returns x as a BSIIndex.
func BSI(x *bsi.Index) BSIAdapter { return BSIAdapter{x} }

// Sum is View.Sum at the current view.
func (a BSIAdapter) Sum(cand *roaring64.Bitmap) bsi.Sums { return a.View().Sum(cand) }

// MinMax is View.MinMax at the current view.
func (a BSIAdapter) MinMax(cand *roaring64.Bitmap) (lo, hi int64, ok bool) {
	return a.View().MinMax(cand)
}

// Count is View.Count at the current view.
func (a BSIAdapter) Count(cand *roaring64.Bitmap) uint64 { return a.View().Count(cand) }

// Others is View.Others at the current view.
func (a BSIAdapter) Others(cand *roaring64.Bitmap) *roaring64.Bitmap { return a.View().Others(cand) }

// HasOthers is View.HasOthers at the current view.
func (a BSIAdapter) HasOthers(cand *roaring64.Bitmap) bool { return a.View().HasOthers(cand) }

// ViewRange is View.Range at the current view.
func (a BSIAdapter) ViewRange(cand *roaring64.Bitmap, lo, hi int64) *roaring64.Bitmap {
	return a.View().Range(cand, lo, hi)
}

// BSIFactory builds a bit-sliced index from b, as bsi.New does.
type BSIFactory func(b bsi.Binding) (BSIIndex, error)

// projectBSI classifies a raw value: an integer, another present value, or
// none.
func projectBSI(v any) bsi.State {
	pv, ok := v.(value.PropertyValue)
	if !ok {
		return bsi.State{}
	}
	if pv.Kind() == value.PropInt64 {
		i, _ := pv.Int64()
		return bsi.State{Kind: bsi.Int, V: i}
	}
	return bsi.State{Kind: bsi.Other}
}

// bsiContent is the content of a bit-sliced index plus the candidate sets
// the checks restrict to: the nodes carrying LabelB.
type bsiContent struct {
	states map[graph.NodeID]bsi.State
	labelB []uint64
}

func expectBSI(st *state) bsiContent {
	c := bsiContent{states: map[graph.NodeID]bsi.State{}}
	for id, n := range st.nodes {
		if n.has(labelB) {
			c.labelB = append(c.labelB, uint64(id))
		}
		if !n.has(labelA) {
			continue
		}
		if pv, ok := n.props[propX]; ok {
			c.states[id] = projectBSI(pv)
		}
	}
	slices.Sort(c.labelB)
	return c
}

// RunBSI runs the bit-sliced index contract: range sets and counts (the
// planner superset of Index.Range, the exact integer View.Range), sums
// (exact 128-bit parts, Int64 with ErrSumOverflow at the int64 boundaries,
// NoPartialOverflow, FloatExact), minimum and maximum, counts and the
// non-integer set equal the brute force over every candidate set, after every
// commit, after more than bsi.MaxDelta writes (a fold), and at the int64
// overflow boundaries; plus the shared contract tests.
func RunBSI(t *testing.T, factory BSIFactory) {
	t.Helper()
	sub := subject[BSIIndex, bsiContent]{
		kind: "bsi", fam: nodeOps,
		fresh: func(w *world) (BSIIndex, error) {
			return factory(bsi.Binding{
				Label: nameA, Property: nameX, LabelID: labelA, PropertyID: propX,
				Project:  projectBSI,
				Eligible: w.eligible,
				Current: func(id graph.NodeID) bsi.State {
					cur, _ := w.current(id)
					return projectBSI(cur)
				},
			})
		},
		expect: expectBSI,
		check:  checkBSI,
		load: func(idx BSIIndex, st *state) error {
			c := expectBSI(st)
			ids := slices.Sorted(maps.Keys(c.states))
			states := make([]bsi.State, len(ids))
			for i, id := range ids {
				states[i] = c.states[id]
			}
			idx.Load(ids, states)
			return nil
		},
		begin: func(m *index.Manager, w *world, _ BSIIndex) *index.BuildLog {
			return m.BeginBoundBuild(w.resolver, labelA, propX)
		},
	}
	runContracts(t, sub)
	t.Run("fold", func(t *testing.T) { testBSIFold(t, testfw.Begin(t), sub) })
	t.Run("overflow", func(t *testing.T) { testBSIOverflow(t, testfw.Begin(t), sub) })
}

// candidates returns the candidate sets a check restricts to: every node,
// the LabelB nodes, and a random subset of the indexed nodes.
func candidates(r *rand.Rand, c bsiContent) []*roaring64.Bitmap {
	sub := roaring64.New()
	for id := range c.states {
		if r.IntN(2) == 0 {
			sub.Add(uint64(id))
		}
	}
	return []*roaring64.Bitmap{nil, roaring64.BitmapOf(c.labelB...), sub}
}

func inCand(cand *roaring64.Bitmap, id graph.NodeID) bool {
	return cand == nil || cand.Contains(uint64(id))
}

func candName(i int) string { return [...]string{"all", "labelB", "subset"}[i] }

func checkBSI(r *rand.Rand, idx BSIIndex, want bsiContent) error {
	ids := slices.Sorted(maps.Keys(want.states))
	var ints []int64
	for _, id := range ids {
		if want.states[id].Kind == bsi.Int {
			ints = append(ints, want.states[id].V)
		}
	}
	for ci, cand := range candidates(r, want) {
		var count []uint64
		var others []uint64
		var vals []int64
		for _, id := range ids {
			if !inCand(cand, id) {
				continue
			}
			count = append(count, uint64(id))
			if st := want.states[id]; st.Kind == bsi.Int {
				vals = append(vals, st.V)
			} else {
				others = append(others, uint64(id))
			}
		}
		cn := candName(ci)
		if got := idx.Count(cand); got != uint64(len(count)) {
			return fmt.Errorf("Count(%s) = %d, want %d", cn, got, len(count))
		}
		if err := equalIDs(fmt.Sprintf("Others(%s)", cn), idx.Others(cand), others); err != nil {
			return err
		}
		if got := idx.HasOthers(cand); got != (len(others) > 0) {
			return fmt.Errorf("HasOthers(%s) = %v, want %v", cn, got, len(others) > 0)
		}
		if err := checkMinMax(cn, vals)(idx.MinMax(cand)); err != nil {
			return err
		}
		if err := checkSums(cn, vals, idx.Sum(cand)); err != nil {
			return err
		}
		bounds := append([]int64{math.MinInt64, math.MaxInt64, 0}, ints...)
		for range 4 {
			lo, hi := testfw.Pick(r, bounds), testfw.Pick(r, bounds)
			var in []uint64
			for _, id := range ids {
				if st := want.states[id]; inCand(cand, id) && st.Kind == bsi.Int && st.V >= lo && st.V <= hi {
					in = append(in, uint64(id))
				}
			}
			if err := equalIDs(fmt.Sprintf("View.Range(%s, %d, %d)", cn, lo, hi), idx.ViewRange(cand, lo, hi), in); err != nil {
				return err
			}
		}
	}
	fb := []float64{math.Inf(-1), math.Inf(1), math.NaN(), 0, -0.5, 0.5, 1 << 53, -(1 << 53), 1<<53 - 1}
	for _, v := range ints {
		f := float64(v)
		fb = append(fb, f, f-0.5, f+0.5)
	}
	for range 8 {
		lo, hi := testfw.Pick(r, fb), testfw.Pick(r, fb)
		got := idx.Range(lo, hi).ToArray()
		if err := checkFloatRange(want, ids, lo, hi, got); err != nil {
			return err
		}
		budget := r.Uint64N(uint64(len(ids)) + 2)
		if err := checkCount(fmt.Sprintf("RangeCount(%v, %v, %d)", lo, hi, budget), budget, uint64(len(got)))(idx.RangeCount(lo, hi, budget)); err != nil {
			return err
		}
	}
	return nil
}

// checkFloatRange checks Index.Range(lo, hi) = got against its documented
// contract: a subset of the indexed nodes holding every node with a
// non-integer value and every integer-valued node whose value lies in
// [lo, hi] (compared exactly); and, when both bounds are exact (not NaN, and
// infinite or of magnitude below 2^53), no other integer-valued node.
func checkFloatRange(c bsiContent, ids []graph.NodeID, lo, hi float64, got []uint64) error {
	what := fmt.Sprintf("Range(%v, %v)", lo, hi)
	exact := func(f float64) bool { return !math.IsNaN(f) && (math.IsInf(f, 0) || math.Abs(f) < 1<<53) }
	inRange := func(v int64) bool {
		if math.IsNaN(lo) || math.IsNaN(hi) {
			return false
		}
		x := new(big.Float).SetInt64(v)
		return x.Cmp(big.NewFloat(lo)) >= 0 && x.Cmp(big.NewFloat(hi)) <= 0
	}
	var must []uint64
	all := make([]uint64, len(ids))
	for i, id := range ids {
		all[i] = uint64(id)
		if st := c.states[id]; st.Kind != bsi.Int || inRange(st.V) {
			must = append(must, uint64(id))
		}
	}
	if missing := minus(must, got); len(missing) > 0 {
		return fmt.Errorf("%s = %v lacks %v: the superset must hold every non-integer value and every integer in range", what, clip(got), clip(missing))
	}
	if extra := minus(got, all); len(extra) > 0 {
		return fmt.Errorf("%s = %v holds %v, which are not indexed", what, clip(got), clip(extra))
	}
	if exact(lo) && exact(hi) {
		if extra := minus(got, must); len(extra) > 0 {
			return fmt.Errorf("%s = %v holds integers outside the exact bounds: %v", what, clip(got), clip(extra))
		}
	}
	return nil
}

func checkMinMax(cn string, vals []int64) func(lo, hi int64, ok bool) error {
	return func(lo, hi int64, ok bool) error {
		if len(vals) == 0 {
			if ok {
				return fmt.Errorf("MinMax(%s) = (%d, %d, true), want ok=false (no integer candidate)", cn, lo, hi)
			}
			return nil
		}
		wlo, whi := slices.Min(vals), slices.Max(vals)
		if !ok || lo != wlo || hi != whi {
			return fmt.Errorf("MinMax(%s) = (%d, %d, %v), want (%d, %d, true)", cn, lo, hi, ok, wlo, whi)
		}
		return nil
	}
}

// checkSums compares s with the exact sums of vals, computed in big.Int.
func checkSums(cn string, vals []int64, s bsi.Sums) error {
	pos, neg, total := new(big.Int), new(big.Int), new(big.Int)
	for _, v := range vals {
		b := big.NewInt(v)
		total.Add(total, b)
		if v >= 0 {
			pos.Add(pos, b)
		} else {
			neg.Sub(neg, b)
		}
	}
	u128 := func(u bsi.U128) *big.Int {
		b := new(big.Int).SetUint64(u.Hi)
		return b.Lsh(b, 64).Or(b, new(big.Int).SetUint64(u.Lo))
	}
	if s.Count != uint64(len(vals)) {
		return fmt.Errorf("Sum(%s).Count = %d, want %d", cn, s.Count, len(vals))
	}
	if u128(s.Pos).Cmp(pos) != 0 || u128(s.Neg).Cmp(neg) != 0 {
		return fmt.Errorf("Sum(%s) = {Pos %v, Neg %v}, want {Pos %v, Neg %v}", cn, u128(s.Pos), u128(s.Neg), pos, neg)
	}
	got, err := s.Int64()
	if total.IsInt64() {
		if err != nil || got != total.Int64() {
			return fmt.Errorf("Sum(%s).Int64() = (%d, %s), want (%d, nil)", cn, got, errString(err), total.Int64())
		}
	} else if !errors.Is(err, bsi.ErrSumOverflow) {
		return fmt.Errorf("Sum(%s).Int64() = (%d, %s), want %w (exact sum %v leaves int64)", cn, got, errString(err), bsi.ErrSumOverflow, total)
	}
	maxI, minNeg := big.NewInt(math.MaxInt64), new(big.Int).Lsh(big.NewInt(1), 63)
	if want := pos.Cmp(maxI) <= 0 && neg.Cmp(minNeg) <= 0; s.NoPartialOverflow() != want {
		return fmt.Errorf("Sum(%s).NoPartialOverflow() = %v, want %v (Pos %v, Neg %v)", cn, !want, want, pos, neg)
	}
	exact := new(big.Int).Lsh(big.NewInt(1), 53)
	if want := pos.Cmp(exact) <= 0 && neg.Cmp(exact) <= 0; s.FloatExact() != want {
		return fmt.Errorf("Sum(%s).FloatExact() = %v, want %v (Pos %v, Neg %v)", cn, !want, want, pos, neg)
	}
	return nil
}

// testBSIFold writes more than bsi.MaxDelta node states through the manager,
// so the delta folds into a new base at least once, checking before and after.
func testBSIFold(t *testing.T, env *testfw.Env, sub subject[BSIIndex, bsiContent]) {
	r := env.Rand()
	w := newWorld()
	idx := newIndex(t, sub, w)
	if err := w.m.CreateIndex("subject", idx); err != nil {
		t.Fatalf("indexconf: CreateIndex: %v", err)
	}
	g := newGen(r, nodeOps, 200)
	const perCommit = 64
	writes := 0
	for writes <= bsi.MaxDelta+perCommit {
		var tx []op
		for len(tx) < perCommit {
			id := testfw.Pick(r, g.ids)
			if _, live := g.plan.nodes[id]; !live {
				tx = append(tx, op{kind: opCreateNode, id: id, labels: 1<<labelA | 1<<labelB, props: map[uint32]value.PropertyValue{propX: g.value(r)}})
			} else {
				tx = append(tx, op{kind: opSetProp, id: id, prop: propX, val: g.value(r)})
			}
			g.plan.apply(tx[len(tx)-1:])
		}
		w.commit(tx)
		writes += perCommit
		if writes == bsi.MaxDelta/2/perCommit*perCommit {
			if err := checkBSI(r, idx, expectBSI(w.st)); err != nil {
				t.Fatalf("indexconf: bsi after %d writes (before the first fold): %v", writes, err)
			}
		}
	}
	if err := checkBSI(r, idx, expectBSI(w.st)); err != nil {
		t.Fatalf("indexconf: bsi after %d writes (past bsi.MaxDelta = %d, so after a fold): %v", writes, bsi.MaxDelta, err)
	}
}

// testBSIOverflow loads value sets whose sums lie just inside, exactly at and
// just beyond the int64 range, through the change path.
func testBSIOverflow(t *testing.T, env *testfw.Env, sub subject[BSIIndex, bsiContent]) {
	r := env.Rand()
	const maxI, minI = math.MaxInt64, math.MinInt64
	cases := []struct {
		name string
		vals []int64
	}{
		{"below-max", []int64{maxI - 2, 1}},
		{"at-max", []int64{maxI - 1, 1}},
		{"beyond-max", []int64{maxI, 1}},
		{"at-min", []int64{minI + 1, -1}},
		{"beyond-min", []int64{minI, -1}},
		{"max-and-min-cancel", []int64{maxI, maxI, minI, minI}},
		{"high-word", []int64{maxI, maxI, maxI, maxI}},
		{"float-exact-edge", []int64{1 << 53, 0}},
		{"float-inexact", []int64{1<<53 + 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			idx := newIndex(t, sub, w)
			if err := w.m.CreateIndex("subject", idx); err != nil {
				t.Fatalf("indexconf: CreateIndex: %v", err)
			}
			var tx []op
			for i, v := range tc.vals {
				tx = append(tx, op{kind: opCreateNode, id: graph.NodeID(i * 70001), labels: 1 << labelA,
					props: map[uint32]value.PropertyValue{propX: value.Int64Value(v)}})
			}
			w.commit(tx)
			if err := checkSums("all", tc.vals, idx.Sum(nil)); err != nil {
				t.Fatalf("indexconf: bsi %s %v: %v", tc.name, tc.vals, err)
			}
			if err := checkBSI(r, idx, expectBSI(w.st)); err != nil {
				t.Fatalf("indexconf: bsi %s %v: %v", tc.name, tc.vals, err)
			}
		})
	}
}
