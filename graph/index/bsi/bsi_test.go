package bsi

import (
	"errors"
	"math"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// model is the reference: a plain map of node states.
type model map[uint64]State

func (m model) in(cand *roaring64.Bitmap, id uint64) bool { return cand == nil || cand.Contains(id) }

func (m model) rangeOf(cand *roaring64.Bitmap, lo, hi int64) *roaring64.Bitmap {
	out := roaring64.New()
	for id, st := range m {
		if st.Kind == Int && st.V >= lo && st.V <= hi && m.in(cand, id) {
			out.Add(id)
		}
	}
	return out
}

func (m model) sum(cand *roaring64.Bitmap) (pos, neg *big.Int, n uint64) {
	pos, neg = new(big.Int), new(big.Int)
	for id, st := range m {
		if st.Kind != Int || !m.in(cand, id) {
			continue
		}
		n++
		if st.V >= 0 {
			pos.Add(pos, big.NewInt(st.V))
		} else {
			neg.Sub(neg, big.NewInt(st.V))
		}
	}
	return pos, neg, n
}

func u128Big(u U128) *big.Int {
	b := new(big.Int).SetUint64(u.Hi)
	b.Lsh(b, 64)
	return b.Or(b, new(big.Int).SetUint64(u.Lo))
}

func newTestIndex(t *testing.T) *Index {
	t.Helper()
	x, err := New(Binding{
		Label: "L", Property: "p", LabelID: 1, PropertyID: 2,
		Project:  func(v any) State { s, _ := v.(State); return s },
		Eligible: func(graph.NodeID) bool { return true },
		Current:  func(graph.NodeID) State { return State{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// genValue draws integers that stress every plane width, the sign, and the
// int64 extremes.
func genValue() *rapid.Generator[int64] {
	return rapid.OneOf(
		rapid.Int64Range(-8, 8),
		rapid.Int64Range(-1<<20, 1<<20),
		rapid.Int64(),
		rapid.SampledFrom([]int64{math.MinInt64, math.MinInt64 + 1, math.MaxInt64, math.MaxInt64 - 1, -1, 0, 1 << 53, -(1 << 53)}),
	)
}

func genState() *rapid.Generator[State] {
	return rapid.Custom(func(t *rapid.T) State {
		switch rapid.IntRange(0, 9).Draw(t, "kind") {
		case 0:
			return State{}
		case 1:
			return State{Kind: Other}
		default:
			return State{Kind: Int, V: genValue().Draw(t, "v")}
		}
	})
}

// TestDifferential checks every View operation against the map model over
// random loads, writes (crossing the fold bound when the draw is long enough),
// candidate sets spanning several parts, and bounds at the extremes.
func TestDifferential(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		x := newTestIndex(t)
		m := model{}
		idGen := rapid.OneOf(rapid.Uint64Range(0, 200), rapid.Uint64Range(1<<16-50, 1<<16+50), rapid.Uint64Range(5<<16, 5<<16+20))
		// Backfill.
		nLoad := rapid.IntRange(0, 300).Draw(rt, "nLoad")
		seen := map[uint64]bool{}
		var ids []graph.NodeID
		var states []State
		for range nLoad {
			id := idGen.Draw(rt, "loadID")
			if seen[id] {
				continue
			}
			seen[id] = true
			st := genState().Draw(rt, "loadState")
			ids = append(ids, graph.NodeID(id))
			states = append(states, st)
			if st.Kind != Absent {
				m[id] = st
			}
		}
		x.Load(ids, states)
		// Writes, some of them past one fold.
		nWrites := rapid.IntRange(0, 400).Draw(rt, "nWrites")
		if rapid.Bool().Draw(rt, "longRun") {
			nWrites += MaxDelta
		}
		for range nWrites {
			id := idGen.Draw(rt, "id")
			st := genState().Draw(rt, "st")
			x.Set(graph.NodeID(id), st)
			if st.Kind == Absent {
				delete(m, id)
			} else {
				m[id] = st
			}
		}
		var cand *roaring64.Bitmap
		if rapid.Bool().Draw(rt, "hasCand") {
			cand = roaring64.New()
			for range rapid.IntRange(0, 200).Draw(rt, "nCand") {
				cand.Add(idGen.Draw(rt, "candID"))
			}
		}
		v := x.View()
		lo, hi := genValue().Draw(rt, "lo"), genValue().Draw(rt, "hi")
		if got, want := v.Range(cand, lo, hi), m.rangeOf(cand, lo, hi); !got.Equals(want) {
			rt.Fatalf("Range(%d, %d) = %v, want %v", lo, hi, got.ToArray(), want.ToArray())
		}
		pos, neg, n := m.sum(cand)
		s := v.Sum(cand)
		if u128Big(s.Pos).Cmp(pos) != 0 || u128Big(s.Neg).Cmp(neg) != 0 || s.Count != n {
			rt.Fatalf("Sum = {%v %v %d}, want {%v %v %d}", u128Big(s.Pos), u128Big(s.Neg), s.Count, pos, neg, n)
		}
		total := new(big.Int).Sub(pos, neg)
		got, err := s.Int64()
		if total.IsInt64() {
			if err != nil || got != total.Int64() {
				rt.Fatalf("Int64 = %d, %v; want %v", got, err, total)
			}
		} else if !errors.Is(err, ErrSumOverflow) {
			rt.Fatalf("Int64 = %d, %v; want ErrSumOverflow for %v", got, err, total)
		}
		var wantLo, wantHi int64
		var wantOK bool
		others, count := roaring64.New(), uint64(0)
		for id, st := range m {
			if !m.in(cand, id) {
				continue
			}
			count++
			if st.Kind == Other {
				others.Add(id)
				continue
			}
			if !wantOK {
				wantLo, wantHi, wantOK = st.V, st.V, true
			}
			wantLo, wantHi = min(wantLo, st.V), max(wantHi, st.V)
		}
		if l, h, ok := v.MinMax(cand); ok != wantOK || l != wantLo || h != wantHi {
			rt.Fatalf("MinMax = %d, %d, %v; want %d, %d, %v", l, h, ok, wantLo, wantHi, wantOK)
		}
		if got := v.Others(cand); !got.Equals(others) {
			rt.Fatalf("Others = %v, want %v", got.ToArray(), others.ToArray())
		}
		if v.HasOthers(cand) != !others.IsEmpty() {
			rt.Fatalf("HasOthers = %v, want %v", v.HasOthers(cand), !others.IsEmpty())
		}
		if got := v.Count(cand); got != count {
			rt.Fatalf("Count = %d, want %d", got, count)
		}
	})
}

// TestSumsLimits pins the identity conditions at their exact edges.
func TestSumsLimits(t *testing.T) {
	cases := []struct {
		name            string
		vals            []int64
		noOverflow, f53 bool
	}{
		{"empty", nil, true, true},
		{"max", []int64{math.MaxInt64}, true, false},
		{"max+1", []int64{math.MaxInt64, 1, -5}, false, false},
		{"min", []int64{math.MinInt64}, true, false},
		{"min-1", []int64{math.MinInt64, -1, 3}, false, false},
		{"2^53", []int64{1 << 53, -(1 << 53)}, true, true},
		{"2^53+1", []int64{1 << 53, 1}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newTestIndex(t)
			ids := make([]graph.NodeID, len(tc.vals))
			states := make([]State, len(tc.vals))
			for i, v := range tc.vals {
				ids[i], states[i] = graph.NodeID(i), State{Kind: Int, V: v}
			}
			x.Load(ids, states)
			s := x.View().Sum(nil)
			if s.NoPartialOverflow() != tc.noOverflow || s.FloatExact() != tc.f53 {
				t.Fatalf("NoPartialOverflow=%v FloatExact=%v, want %v %v", s.NoPartialOverflow(), s.FloatExact(), tc.noOverflow, tc.f53)
			}
		})
	}
}

// TestIntRange pins the float-to-integer bound conversion.
func TestIntRange(t *testing.T) {
	cases := []struct {
		lo, hi        float64
		ilo, ihi      int64
		empty, wantOK bool
	}{
		{1.5, 3.5, 2, 3, false, true},
		{-2.5, -0.5, -2, -1, false, true},
		{2, 2, 2, 2, false, true},
		{2.1, 2.9, 3, 2, true, true},
		{math.Inf(-1), 4, math.MinInt64, 4, false, true},
		{4, math.Inf(1), 4, math.MaxInt64, false, true},
		{math.Inf(1), math.Inf(1), 0, 0, true, true},
		{math.NaN(), 1, 0, 0, false, false},
		{1 << 53, 1 << 54, 0, 0, false, false},
		{-(1 << 53), 0, 0, 0, false, false},
	}
	for _, tc := range cases {
		ilo, ihi, empty, ok := IntRange(tc.lo, tc.hi)
		if ok != tc.wantOK || empty != tc.empty || (ok && !empty && (ilo != tc.ilo || ihi != tc.ihi)) {
			t.Errorf("IntRange(%v, %v) = %d, %d, %v, %v; want %d, %d, %v, %v", tc.lo, tc.hi, ilo, ihi, empty, ok, tc.ilo, tc.ihi, tc.empty, tc.wantOK)
		}
	}
}

// TestIndexRangeSuperset checks the planner access: integers in range plus
// every non-integer node.
func TestIndexRangeSuperset(t *testing.T) {
	x := newTestIndex(t)
	x.Load([]graph.NodeID{1, 2, 3, 4}, []State{{Kind: Int, V: 5}, {Kind: Int, V: 50}, {Kind: Other}, {}})
	if got := x.Range(4.5, 6).ToArray(); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("Range = %v, want [1 3]", got)
	}
	if n, exact := x.RangeCount(math.Inf(-1), math.Inf(1), 1); exact || n != 2 {
		t.Fatalf("RangeCount = %d, %v; want 2, false", n, exact)
	}
	if got := x.Range(math.NaN(), 1).GetCardinality(); got != 3 {
		t.Fatalf("Range(NaN) = %d nodes, want every indexed node (3)", got)
	}
}

// TestApplyRules checks the maintenance rules from each delivery path.
func TestApplyRules(t *testing.T) {
	eligible := true
	cur := State{Kind: Int, V: 9}
	x, err := New(Binding{
		Label: "L", Property: "p", LabelID: 1, PropertyID: 2,
		Project:  func(v any) State { s, _ := v.(State); return s },
		Eligible: func(graph.NodeID) bool { return eligible },
		Current:  func(graph.NodeID) State { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(id uint64) (int64, bool) {
		r := x.View().Range(roaring64.BitmapOf(id), math.MinInt64, math.MaxInt64)
		if r.IsEmpty() {
			return 0, false
		}
		s := x.View().Sum(roaring64.BitmapOf(id))
		v, _ := s.Int64()
		return v, true
	}
	x.Apply(index.Change{Op: index.OpSetNodeProperty, Node: 1, Property: 2, NewValue: State{Kind: Int, V: 3}})
	if v, ok := get(1); !ok || v != 3 {
		t.Fatalf("after set: %d, %v", v, ok)
	}
	x.Apply(index.Change{Op: index.OpSetNodeProperty, Node: 1, Property: 99, NewValue: State{Kind: Int, V: 4}})
	if v, _ := get(1); v != 3 {
		t.Fatalf("a foreign property changed the index: %d", v)
	}
	x.Apply(index.Change{Op: index.OpRemoveNodeLabel, Node: 1, Label: 1})
	if _, ok := get(1); ok {
		t.Fatal("label removal kept the node")
	}
	x.Apply(index.Change{Op: index.OpAddNodeLabel, Node: 1, Label: 1})
	if v, ok := get(1); !ok || v != 9 {
		t.Fatalf("label add: %d, %v", v, ok)
	}
	x.ApplyResolved(index.Change{Op: index.OpAddNodeLabel, Node: 2, Label: 1}, State{Kind: Int, V: -7}, true)
	if v, ok := get(2); !ok || v != -7 {
		t.Fatalf("resolved add: %d, %v", v, ok)
	}
	x.ApplyResolved(index.Change{Op: index.OpSetNodeProperty, Node: 2, Property: 2, NewValue: State{Kind: Int, V: 1}}, nil, false)
	if _, ok := get(2); ok {
		t.Fatal("ineligible resolved set kept the node")
	}
	x.Apply(index.Change{Op: index.OpDelNodeProperty, Node: 1, Property: 2})
	if _, ok := get(1); ok {
		t.Fatal("property delete kept the node")
	}
}

// TestConcurrentReadWrite runs readers against a writer that crosses several
// folds. Every reader checks an invariant each published view must hold: the
// writer keeps the sum of the values at zero after each pair of writes, and a
// view between the two writes of a pair shows a sum of the pending value only.
func TestConcurrentReadWrite(t *testing.T) {
	x := newTestIndex(t)
	const writes = 3 * MaxDelta
	var done atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			for !done.Load() {
				v := x.View()
				s := v.Sum(nil)
				total, err := s.Int64()
				if err != nil {
					errs <- err
					return
				}
				// Node 0 holds +k and node 1 holds -k after a full pair; mid-pair
				// node 0 is ahead by at most one step.
				if total < 0 || total > 1 {
					errs <- errors.New("view exposed a torn pair")
					return
				}
				if c := v.Range(nil, math.MinInt64, math.MaxInt64).GetCardinality(); c > 2 {
					errs <- errors.New("more nodes than written")
					return
				}
			}
		})
	}
	for k := int64(1); k <= writes/2; k++ {
		x.Set(0, State{Kind: Int, V: k})
		x.Set(1, State{Kind: Int, V: -k + 1})
		x.Set(1, State{Kind: Int, V: -k})
	}
	done.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestIndexRangeMemoFollowsWrites: the planner range memo serves a repeated
// query at the same view and never a stale one after a write, and callers own
// the bitmaps they receive.
func TestIndexRangeMemoFollowsWrites(t *testing.T) {
	x := newTestIndex(t)
	x.Load([]graph.NodeID{1, 2}, []State{{Kind: Int, V: 5}, {Kind: Int, V: 50}})
	if n, _ := x.RangeCount(0, 10, 100); n != 1 {
		t.Fatalf("RangeCount = %d, want 1", n)
	}
	got := x.Range(0, 10)
	got.Add(99) // the caller owns its copy
	if again := x.Range(0, 10); again.GetCardinality() != 1 || !again.Contains(1) {
		t.Fatalf("memo result was mutated: %v", again.ToArray())
	}
	x.Set(2, State{Kind: Int, V: 7})
	if r := x.Range(0, 10); r.GetCardinality() != 2 {
		t.Fatalf("Range after a write = %v, want [1 2]", r.ToArray())
	}
}
