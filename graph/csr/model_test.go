package csr_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// arcRec is one arc of the CSR model: source, destination, weight and stable
// handle (0 for a snapshot without a handle column).
type arcRec struct {
	src, dst graph.NodeID
	w        float64
	h        uint64
}

func cmpArcRec(a, b arcRec) int {
	return cmp.Or(cmp.Compare(a.src, b.src), cmp.Compare(a.dst, b.dst), cmp.Compare(a.h, b.h),
		cmp.Compare(math.Float64bits(a.w), math.Float64bits(b.w)))
}

// diffArcSets compares two arc multisets and describes the first difference.
func diffArcSets(want, got []arcRec) error {
	want, got = slices.Clone(want), slices.Clone(got)
	slices.SortFunc(want, cmpArcRec)
	slices.SortFunc(got, cmpArcRec)
	for i := 0; i < len(want) || i < len(got); i++ {
		switch {
		case i == len(got):
			return fmt.Errorf("missing arc %+v (%d arcs, want %d)", want[i], len(got), len(want))
		case i == len(want):
			return fmt.Errorf("unexpected arc %+v (%d arcs, want %d)", got[i], len(got), len(want))
		case cmpArcRec(want[i], got[i]) != 0:
			return fmt.Errorf("arc %+v where %+v was expected (%d arcs, want %d)", got[i], want[i], len(got), len(want))
		}
	}
	return nil
}

// csrArcs reads every arc of c through NeighboursByID, with the handle
// column when c has one.
func csrArcs(c *csr.CSR[float64]) []arcRec {
	var as []arcRec
	vs, hs := c.VerticesSlice(), c.HandlesSlice()
	for src := range c.MaxNodeID() {
		k := vs[src]
		for d, w := range c.NeighboursByID(src) {
			a := arcRec{src: src, dst: d, w: w}
			if hs != nil {
				a.h = hs[k]
			}
			k++
			as = append(as, a)
		}
	}
	return as
}

// checkCSR requires c to be well-formed, run-ordered when ordered is set,
// of Size len(want) and to hold exactly the arcs of want.
func checkCSR(c *csr.CSR[float64], want []arcRec, ordered bool) error {
	if err := c.Validate(); err != nil {
		return fmt.Errorf("Validate: %w", err)
	}
	if ordered && !c.RunsOrdered() {
		return errors.New("runs are not ordered by (destination, handle)")
	}
	if c.Size() != uint64(len(want)) {
		return fmt.Errorf("Size = %d, want %d", c.Size(), len(want))
	}
	if err := diffArcSets(want, csrArcs(c)); err != nil {
		return fmt.Errorf("arcs: %w", err)
	}
	return nil
}

// symmetricModel applies BuildSymmetric's rules: a non-loop arc yields
// itself and its mirror with the same weight and handle, a self-loop is kept
// once, and nothing is merged.
func symmetricModel(arcs []arcRec) []arcRec {
	out := make([]arcRec, 0, 2*len(arcs))
	for _, a := range arcs {
		out = append(out, a)
		if a.src != a.dst {
			out = append(out, arcRec{a.dst, a.src, a.w, a.h})
		}
	}
	return out
}

// checkSymmetric requires s to be the symmetric projection of a CSR holding
// arcs with order nodes.
func checkSymmetric(s *csr.CSR[float64], arcs []arcRec, order uint64) error {
	if err := checkCSR(s, symmetricModel(arcs), true); err != nil {
		return err
	}
	switch {
	case !s.KnownSymmetric() || !s.IsSymmetric():
		return fmt.Errorf("KnownSymmetric %v, IsSymmetric %v, want true", s.KnownSymmetric(), s.IsSymmetric())
	case s.BuildReverse() != s:
		return errors.New("BuildReverse of a symmetric CSR must return the CSR itself")
	case s.Order() != order:
		return fmt.Errorf("Order = %d, want %d (carried over)", s.Order(), order)
	}
	return nil
}

// randArcs draws m arcs over n nodes with frequent parallel arcs and
// self-loops; handles are distinct when handled is set, else 0.
func randArcs(r *rand.Rand, n, m int, handled bool) []arcRec {
	as := make([]arcRec, 0, m)
	for i := range m {
		a := arcRec{src: graph.NodeID(r.IntN(n)), dst: graph.NodeID(r.IntN(n)), w: randgen.Float64(r, -1e6, 1e6)}
		switch y := r.IntN(10); {
		case y == 0:
			a.dst = a.src
		case y < 3 && len(as) > 0:
			p := as[r.IntN(len(as))]
			a.src, a.dst = p.src, p.dst
		}
		if handled {
			a.h = uint64(i) + 1
		}
		as = append(as, a)
	}
	return as
}

// toArrays lays arcs out as CSR columns over n nodes, grouped by source in
// arc order (runs unordered). handles is nil unless handled.
func toArrays(arcs []arcRec, n int, handled bool) (vs []uint64, es []graph.NodeID, ws []float64, hs []uint64) {
	vs = make([]uint64, n+1)
	for _, a := range arcs {
		vs[a.src+1]++
	}
	for i := 1; i <= n; i++ {
		vs[i] += vs[i-1]
	}
	es, ws = make([]graph.NodeID, len(arcs)), make([]float64, len(arcs))
	if handled {
		hs = make([]uint64, len(arcs))
	}
	next := slices.Clone(vs[:n])
	for _, a := range arcs {
		k := next[a.src]
		next[a.src]++
		es[k], ws[k] = a.dst, a.w
		if handled {
			hs[k] = a.h
		}
	}
	return vs, es, ws, hs
}

// TestCSRFromArraysValidate requires FromArrays + Validate to accept random
// well-formed arrays holding exactly their arcs, OrderRuns to order them
// without changing the multiset, and Validate to refuse each malformed shape.
func TestCSRFromArraysValidate(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 20) {
		n := testfw.IntBetween(r, 0, 40)
		m := 0
		if n > 0 {
			m = r.IntN(4 * n)
		}
		arcs := randArcs(r, max(n, 1), m, false)
		vs, es, ws, _ := toArrays(arcs, n, false)
		c := csr.FromArrays(vs, es, ws, uint64(n), uint64(len(es)))
		if err := checkCSR(c, arcs, false); err != nil {
			t.Fatalf("iteration %d (n=%d, m=%d): FromArrays: %v", i, n, m, err)
		}
		csr.OrderRuns(vs, es, ws, nil)
		if err := checkCSR(csr.FromArrays(vs, es, ws, uint64(n), uint64(len(es))), arcs, true); err != nil {
			t.Fatalf("iteration %d (n=%d, m=%d): after OrderRuns: %v", i, n, m, err)
		}
	}

	malformed := []struct {
		name string
		// shape mutates valid columns of n >= 2 nodes and m >= 1 arcs.
		shape func(r *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64)
	}{
		{"empty-offsets", func(_ *rand.Rand, _ []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			return []uint64{}, es, ws
		}},
		{"last-offset-mismatch", func(_ *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			vs[len(vs)-1]++
			return vs, es, ws
		}},
		{"non-monotone-offsets", func(r *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			vs[1+r.IntN(len(vs)-2)] = vs[len(vs)-1] + 1
			return vs, es, ws
		}},
		{"destination-at-max", func(r *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			es[r.IntN(len(es))] = graph.NodeID(len(vs) - 1)
			return vs, es, ws
		}},
		{"destination-far-beyond-max", func(r *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			es[r.IntN(len(es))] = math.MaxUint64
			return vs, es, ws
		}},
		{"weights-short", func(_ *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			return vs, es, ws[:len(ws)-1]
		}},
		{"weights-long", func(_ *rand.Rand, vs []uint64, es []graph.NodeID, ws []float64) ([]uint64, []graph.NodeID, []float64) {
			return vs, es, append(ws, 1)
		}},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			n := testfw.IntBetween(r, 2, 20)
			vs, es, ws, _ := toArrays(randArcs(r, n, testfw.IntBetween(r, 1, 3*n), false), n, false)
			vs, es, ws = tc.shape(r, vs, es, ws)
			err := csr.FromArrays(vs, es, ws, uint64(n), uint64(len(es))).Validate()
			if !errors.Is(err, csr.ErrMalformedCSR) {
				t.Fatalf("Validate = %v, want an error wrapping ErrMalformedCSR", err)
			}
		})
	}
}

// adjFixture is a random AdjList built with caller handles, and the model of
// its arcs in NodeID space.
type adjFixture struct {
	adj  *adjlist.AdjList[int64, float64]
	arcs []arcRec
}

// randAdj builds an AdjList over k keys with AddEdgeH (parallel arcs and
// self-loops included) and RemoveEdgeByHandle, tracking the model by handle.
func randAdj(t *testing.T, r *rand.Rand) adjFixture {
	t.Helper()
	adj := adjlist.New[int64, float64](adjlist.Config{})
	k := testfw.IntBetween(r, 1, 30)
	keys := make([]int64, k)
	for i := range keys {
		keys[i] = randgen.Int64(r, math.MinInt64, math.MaxInt64)
	}
	type keyed struct {
		s, d int64
		w    float64
		h    uint64
	}
	var live []keyed
	for i := range testfw.IntBetween(r, 0, 6*k) {
		if r.IntN(5) == 0 && len(live) > 0 {
			j := r.IntN(len(live))
			e := live[j]
			ok, err := adj.RemoveEdgeByHandle(e.s, e.d, e.h)
			if err != nil || !ok {
				t.Fatalf("RemoveEdgeByHandle(%d, %d, %d) = %v, %v", e.s, e.d, e.h, ok, err)
			}
			live = slices.Delete(live, j, j+1)
			continue
		}
		e := keyed{s: keys[r.IntN(k)], d: keys[r.IntN(k)], w: randgen.Float64(r, -1e6, 1e6), h: uint64(i) + 1}
		if r.IntN(10) == 0 {
			e.d = e.s
		}
		if err := adj.AddEdgeH(e.s, e.d, e.w, e.h); err != nil {
			t.Fatalf("AddEdgeH: %v", err)
		}
		live = append(live, e)
	}
	if r.IntN(3) == 0 { // a node without edges
		if err := adj.AddNode(randgen.Int64(r, math.MinInt64, math.MaxInt64)); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
	}
	f := adjFixture{adj: adj}
	for _, e := range live {
		s, _ := adj.Mapper().Lookup(e.s)
		d, _ := adj.Mapper().Lookup(e.d)
		f.arcs = append(f.arcs, arcRec{s, d, e.w, e.h})
	}
	return f
}

// sameColumns reports whether a and b are equal column by column.
func sameColumns(a, b *csr.CSR[float64]) bool {
	bits := func(ws []float64) []uint64 {
		out := make([]uint64, len(ws))
		for i, w := range ws {
			out[i] = math.Float64bits(w)
		}
		return out
	}
	return slices.Equal(a.VerticesSlice(), b.VerticesSlice()) && slices.Equal(a.EdgesSlice(), b.EdgesSlice()) &&
		slices.Equal(bits(a.WeightsSlice()), bits(b.WeightsSlice())) && slices.Equal(a.HandlesSlice(), b.HandlesSlice()) &&
		a.Order() == b.Order() && a.Size() == b.Size()
}

// TestCSRBuildFromAdjList requires every BuildFromAdjList variant to equal
// the model adjacency: the plain build, Ctx (equal columns; a cancelled
// context returns its error and no CSR), Live and AsOf (arcs of rejected
// nodes omitted), and BuildSymmetricFromAdjList equal to the two-step
// projection; and BuildReverse, BuildSymmetric and LiveMask of the result to
// follow their rules.
func TestCSRBuildFromAdjList(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 12) {
		f := randAdj(t, r)
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("fixture %d (%d arcs): %s", i, len(f.arcs), fmt.Sprintf(format, args...))
		}
		c := csr.BuildFromAdjList(f.adj)
		if err := checkCSR(c, f.arcs, true); err != nil {
			fail("BuildFromAdjList: %v", err)
		}
		if c.Order() != f.adj.Order() {
			fail("BuildFromAdjList Order = %d, want %d", c.Order(), f.adj.Order())
		}
		cc, err := csr.BuildFromAdjListCtx(t.Context(), f.adj)
		if err != nil || !sameColumns(c, cc) {
			fail("BuildFromAdjListCtx = (equal %v, %v), want the BuildFromAdjList columns", err == nil && sameColumns(c, cc), err)
		}
		dead, cancel := context.WithCancel(t.Context())
		cancel()
		if cd, err := csr.BuildFromAdjListCtx(dead, f.adj); cd != nil || !errors.Is(err, context.Canceled) {
			fail("BuildFromAdjListCtx with a cancelled context = (%v, %v), want (nil, context.Canceled)", cd, err)
		}

		live := map[graph.NodeID]bool{}
		f.adj.Mapper().Walk(func(id graph.NodeID, _ int64) bool {
			live[id] = r.IntN(4) > 0
			return true
		})
		keep := func(id graph.NodeID) bool { return live[id] }
		var liveArcs []arcRec
		for _, a := range f.arcs {
			if keep(a.src) && keep(a.dst) {
				liveArcs = append(liveArcs, a)
			}
		}
		if err := checkCSR(csr.BuildFromAdjListLive(f.adj, keep), liveArcs, true); err != nil {
			fail("BuildFromAdjListLive: %v", err)
		}
		if !sameColumns(csr.BuildFromAdjListLive(f.adj, nil), c) {
			fail("BuildFromAdjListLive with a nil predicate differs from BuildFromAdjList")
		}
		if err := checkCSR(csr.BuildFromAdjListAsOf(f.adj, keep, r.Uint64(), r.Uint64()), liveArcs, true); err != nil {
			fail("BuildFromAdjListAsOf: %v", err)
		}

		rv := c.BuildReverse()
		rev := make([]arcRec, 0, len(f.arcs))
		for _, a := range f.arcs {
			rev = append(rev, arcRec{a.dst, a.src, a.w, a.h})
		}
		if err := checkCSR(rv, rev, true); err != nil {
			fail("BuildReverse: %v", err)
		}
		sym := c.BuildSymmetric()
		if err := checkSymmetric(sym, f.arcs, c.Order()); err != nil {
			fail("BuildSymmetric: %v", err)
		}
		if one := csr.BuildSymmetricFromAdjList(f.adj); !sameColumns(one, sym) || !one.KnownSymmetric() {
			fail("BuildSymmetricFromAdjList differs from BuildFromAdjList(adj).BuildSymmetric()")
		}
		if err := checkLiveMask(c.LiveMask(), f.arcs, c.MaxNodeID()); err != nil {
			fail("LiveMask: %v", err)
		}
	}
}

// TestCSRSymmetricRules pins BuildSymmetric's rules on fixed shapes.
func TestCSRSymmetricRules(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name string
		arcs [][2]int64 // key pairs; weights and handles are assigned in order
	}{
		{"non-loop-mirrored", [][2]int64{{1, 2}}},
		{"loop-kept-once", [][2]int64{{1, 1}}},
		{"parallel-not-merged", [][2]int64{{1, 2}, {1, 2}}},
		{"reciprocal-pair-two-parallel-per-side", [][2]int64{{1, 2}, {2, 1}}},
		{"loop-and-parallel-loops", [][2]int64{{3, 3}, {3, 3}, {3, 4}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			adj := adjlist.New[int64, float64](adjlist.Config{})
			var arcs []arcRec
			for i, p := range tc.arcs {
				if err := adj.AddEdgeH(p[0], p[1], float64(i)+0.5, uint64(i)+10); err != nil {
					t.Fatal(err)
				}
			}
			for i, p := range tc.arcs {
				s, _ := adj.Mapper().Lookup(p[0])
				d, _ := adj.Mapper().Lookup(p[1])
				arcs = append(arcs, arcRec{s, d, float64(i) + 0.5, uint64(i) + 10})
			}
			c := csr.BuildFromAdjList(adj)
			if err := checkSymmetric(c.BuildSymmetric(), arcs, c.Order()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// checkLiveMask requires mask to have length maxID and to be true exactly
// for the nodes with an incident arc.
func checkLiveMask(mask []bool, arcs []arcRec, maxID graph.NodeID) error {
	if uint64(len(mask)) != uint64(maxID) {
		return fmt.Errorf("length %d, want MaxNodeID %d", len(mask), maxID)
	}
	want := make([]bool, len(mask))
	for _, a := range arcs {
		want[a.src], want[a.dst] = true, true
	}
	for i := range mask {
		if mask[i] != want[i] {
			return fmt.Errorf("mask[%d] = %v, want %v", i, mask[i], want[i])
		}
	}
	return nil
}

// checkIntersection requires got to be the ascending, duplicate-free
// intersection of the destination sets of runs.
func checkIntersection(got []graph.NodeID, runs [][]graph.NodeID) error {
	count := map[graph.NodeID]int{}
	for _, run := range runs {
		for _, d := range slices.Compact(slices.Sorted(slices.Values(run))) {
			count[d]++
		}
	}
	var want []graph.NodeID
	for d, c := range count {
		if c == len(runs) {
			want = append(want, d)
		}
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("intersection = %v, want %v", got, want)
	}
	return nil
}

// TestCSRIntersector requires a reused Intersector to yield, for 1 to
// MaxIntersectWays ranges of an ordered CSR, the ascending set intersection
// of their destinations, and Init to refuse no ranges, more than
// MaxIntersectWays ranges and any empty range.
func TestCSRIntersector(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var it csr.Intersector
	for i := range testfw.AtLeast(r, 40) {
		n := testfw.IntBetween(r, 1, 12)
		arcs := randArcs(r, n, testfw.IntBetween(r, n, 10*n), false)
		vs, es, ws, _ := toArrays(arcs, n, false)
		csr.OrderRuns(vs, es, ws, nil)
		c := csr.FromArrays(vs, es, ws, uint64(n), uint64(len(es)))
		k := testfw.IntBetween(r, 1, csr.MaxIntersectWays)
		ranges := make([]csr.Range, k)
		runs := make([][]graph.NodeID, k)
		empty := false
		for j := range ranges {
			rg, ok := c.NeighbourRange(graph.NodeID(r.IntN(n)))
			if !ok {
				t.Fatalf("NeighbourRange of a node in range reported absent")
			}
			ranges[j], runs[j] = rg, rg.Edges[rg.Start:rg.End]
			empty = empty || rg.Len() == 0
		}
		var got []graph.NodeID
		if it.Init(ranges) {
			for d, ok := it.Next(); ok; d, ok = it.Next() {
				got = append(got, d)
			}
		} else if !empty {
			t.Fatalf("iteration %d: Init refused %d non-empty ranges", i, k)
		}
		if err := checkIntersection(got, runs); err != nil {
			t.Fatalf("iteration %d (k=%d): %v", i, k, err)
		}
	}
	rg := csr.Range{Edges: []graph.NodeID{1, 2}, Start: 0, End: 2}
	refused := []struct {
		name   string
		ranges []csr.Range
	}{
		{"none", nil},
		{"too-many", slices.Repeat([]csr.Range{rg}, csr.MaxIntersectWays+1)},
		{"one-empty", []csr.Range{rg, {Edges: rg.Edges, Start: 1, End: 1}}},
	}
	for _, tc := range refused {
		if it.Init(tc.ranges) {
			t.Errorf("Init(%s) = true, want false", tc.name)
		}
		if _, ok := it.Next(); ok {
			t.Errorf("Next after a refused Init(%s) yielded a value", tc.name)
		}
	}
}

// TestCSRFromRunsBudget requires OrderRuns (through FromRunsBudget) to order
// runs, long ones included, without changing the arc multiset; a budget too
// small for the ordering scratch to return an error wrapping
// memtrack.ErrPoolExhausted with the columns untouched and the account
// balanced after ReleaseAll; and a successful build's Release to balance it.
func TestCSRFromRunsBudget(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 8) {
		n := testfw.IntBetween(r, 1, 6)
		var m int
		switch i % 3 {
		case 0:
			m = testfw.IntBetween(r, 2*n, 8*n) // runs mostly within the insertion-sort cutoff (32)
		case 1:
			m = testfw.IntBetween(r, 40*n, 80*n) // runs above it
		default:
			m = 300 * n // runs above the radix cutoff (256)
		}
		arcs := randArcs(r, n, m, true)
		vs, es, ws, hs := toArrays(arcs, n, true)

		tight, err := memtrack.NewBudget(16, 0)
		if err != nil {
			t.Fatal(err)
		}
		acct, err := tight.Account("csr-tight")
		if err != nil {
			t.Fatal(err)
		}
		res, err := csr.NewReservation(acct)
		if err != nil {
			t.Fatal(err)
		}
		var longest uint64
		for j := range n {
			longest = max(longest, vs[j+1]-vs[j])
		}
		es0, ws0, hs0 := slices.Clone(es), slices.Clone(ws), slices.Clone(hs)
		c, err := csr.FromRunsBudget(slices.Clone(vs), es0, ws0, hs0, uint64(n), res)
		switch {
		case longest <= 32: // runs within the insertion-sort cutoff allocate, so charge, nothing
			if err != nil {
				t.Fatalf("iteration %d: FromRunsBudget of runs of at most %d arcs over a 16-byte budget: %v, want success (no scratch)", i, longest, err)
			}
			if cerr := checkCSR(c, arcs, true); cerr != nil {
				t.Fatalf("iteration %d: FromRunsBudget: %v", i, cerr)
			}
			c.Release()
		case c != nil || !errors.Is(err, memtrack.ErrPoolExhausted):
			t.Fatalf("iteration %d: FromRunsBudget of a %d-arc run over a 16-byte budget = (%v, %v), want (nil, ErrPoolExhausted)", i, longest, c != nil, err)
		case !slices.Equal(es0, es) || !slices.Equal(ws0, ws) || !slices.Equal(hs0, hs):
			t.Fatalf("iteration %d: a refused FromRunsBudget reordered the columns", i)
		default:
			res.ReleaseAll()
		}
		if u := acct.Used(); u != 0 {
			t.Fatalf("iteration %d: account holds %d bytes after the refused build was released, want 0", i, u)
		}

		ample, err := memtrack.NewBudget(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		acct2, err := ample.Account("csr-ample")
		if err != nil {
			t.Fatal(err)
		}
		res2, err := csr.NewReservation(acct2)
		if err != nil {
			t.Fatal(err)
		}
		c, err = csr.FromRunsBudget(vs, es, ws, hs, uint64(n), res2)
		if err != nil {
			t.Fatalf("iteration %d: FromRunsBudget with an unbounded budget: %v", i, err)
		}
		if err := checkCSR(c, arcs, true); err != nil {
			t.Fatalf("iteration %d: FromRunsBudget: %v", i, err)
		}
		c.Release()
		if u := acct2.Used(); u != 0 {
			t.Fatalf("iteration %d: account holds %d bytes after Release, want 0", i, u)
		}
	}
}

// TestCSRModelDetectors feeds every CSR model check a deliberately broken
// input and requires it to report the defect with the expected message.
func TestCSRModelDetectors(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name   string
		detect func(r *rand.Rand) error
		want   string
	}{
		{"csr-dropped-arc", func(r *rand.Rand) error {
			arcs := randArcs(r, 5, 30, false)
			vs, es, ws, _ := toArrays(arcs[1:], 5, false)
			return checkCSR(csr.FromArrays(vs, es, ws, 5, uint64(len(es))), arcs, false)
		}, "Size = 29, want 30"},
		{"csr-weights-permuted-apart-from-arcs", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}, {0, 2, 2, 0}}
			vs, es, ws, _ := toArrays(arcs, 3, false)
			ws[0], ws[1] = ws[1], ws[0]
			return checkCSR(csr.FromArrays(vs, es, ws, 3, 2), arcs, false)
		}, "arcs: arc"},
		{"csr-unordered-runs", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 2, 1, 0}, {0, 1, 2, 0}}
			vs, es, ws, _ := toArrays(arcs, 3, false)
			return checkCSR(csr.FromArrays(vs, es, ws, 3, 2), arcs, true)
		}, "runs are not ordered"},
		{"symmetric-of-a-directed-csr", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}}
			vs, es, ws, _ := toArrays(arcs, 2, false)
			return checkSymmetric(csr.FromArrays(vs, es, ws, 2, 1), arcs, 2)
		}, "Size = 1, want 2"},
		{"symmetric-merged-reciprocal-pair", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}, {1, 0, 1, 0}}
			vs, es, ws, _ := toArrays(arcs, 2, false)
			return checkSymmetric(csr.FromArrays(vs, es, ws, 2, 2), arcs, 2)
		}, "Size = 2, want 4"},
		{"livemask-bit-flipped", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 2, 1, 0}}
			return checkLiveMask([]bool{true, true, true}, arcs, 3)
		}, "mask[1] = true, want false"},
		{"intersection-extra-element", func(r *rand.Rand) error {
			return checkIntersection([]graph.NodeID{1, 2}, [][]graph.NodeID{{1, 2}, {1, 3}})
		}, "intersection = [1 2], want [1]"},
		{"intersection-duplicate", func(r *rand.Rand) error {
			return checkIntersection([]graph.NodeID{1, 1}, [][]graph.NodeID{{1, 1}, {1}})
		}, "want [1]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			err := tc.detect(env.Rand())
			if err == nil {
				t.Fatal("the check accepted the broken input")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("report %q lacks %q", err, tc.want)
			}
		})
	}
}
