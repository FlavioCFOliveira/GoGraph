package exec

// revtofwd_memo_test.go — rmp #2243 / #2244: the reverse→forward position table
// is built once per CSR pair, not once per Init.
//
// Init runs once per OUTER ROW under a CorrelatedApply, so these tests drive the
// operators the way that apply does: set the next outer row, re-Init, drain. The
// "before" arm reproduces the pre-memo behaviour by discarding the memo before
// every Init, which forces the build HEAD performed on every Init; the two arms
// must emit the same rows in the same order. A wrong table does not fail loudly —
// it hydrates a hop to a different relationship instance between the same two
// nodes — so the fixtures include parallel edges and self-loops, where that is
// observable in the emitted relationship ids.

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// memoRowsInput yields a fixed set of rows, restarting on every Init, so a test
// can play the part of the Argument leaf a CorrelatedApply re-Inits per outer row.
type memoRowsInput struct {
	rows []Row
	i    int
}

func (in *memoRowsInput) Init(context.Context) error { in.i = 0; return nil }
func (in *memoRowsInput) Close() error               { return nil }
func (in *memoRowsInput) Next(out *Row) (bool, error) {
	if in.i >= len(in.rows) {
		return false, nil
	}
	*out = in.rows[in.i]
	in.i++
	return true, nil
}

// drainCopy drains op and returns deep copies of its rows (operators reuse
// their output buffer).
func drainCopy(t *testing.T, op Operator) []Row {
	t.Helper()
	var out []Row
	for {
		var r Row
		ok, err := op.Next(&r)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			return out
		}
		cp := make(Row, len(r))
		for i, v := range r {
			if l, isList := v.(expr.ListValue); isList {
				v = slices.Clone(l)
			}
			cp[i] = v
		}
		out = append(out, cp)
	}
}

func TestRevToFwdMemo_ReusesTheSamePairAndRebuildsADifferentOne(t *testing.T) {
	t.Parallel()
	a := biTestGraph{4, [][2]int{{0, 1}, {0, 1}, {1, 2}, {2, 0}, {3, 3}}}
	b := biTestGraph{4, [][2]int{{1, 0}, {2, 1}, {2, 1}, {3, 2}}}
	af, ar := a.csrPair()
	bf, br := b.csrPair()
	build := func(f, r *biCSR) []uint64 {
		return buildRevToFwd(f.vertices, f.edges, f.handles, r.vertices, r.edges, r.handles)
	}
	get := func(m *revToFwdMemo, f, r *biCSR) []uint64 {
		return m.get(f.vertices, f.edges, f.handles, r.vertices, r.edges, r.handles)
	}

	var m revToFwdMemo
	first := get(&m, af, ar)
	if !slices.Equal(first, build(af, ar)) {
		t.Fatalf("first table %v, want %v", first, build(af, ar))
	}
	if again := get(&m, af, ar); &again[0] != &first[0] {
		t.Fatal("the same CSR pair rebuilt the table; the memo must return the table it holds")
	}
	other := get(&m, bf, br)
	if !slices.Equal(other, build(bf, br)) {
		t.Fatalf("a DIFFERENT pair returned %v, want %v: a stale table hydrates the wrong relationship", other, build(bf, br))
	}
	if back := get(&m, af, ar); !slices.Equal(back, build(af, ar)) {
		t.Fatalf("returning to the first pair gave %v, want %v", back, build(af, ar))
	}
}

func TestAllShortestPathsInit_RevToFwdIsBuiltOnce(t *testing.T) {
	t.Parallel()
	g := biTestGraph{5, [][2]int{{0, 1}, {0, 1}, {1, 2}, {2, 3}, {3, 1}, {4, 4}, {3, 4}}}
	for _, dir := range []Direction{DirIn, DirBoth} {
		op := slotCountAllOperator(t, g, dir, nil)
		first := op.revToFwd
		if len(first) == 0 {
			t.Fatalf("dir %v: no table after the first Init", dir)
		}
		snapshot := slices.Clone(first)
		if err := op.Init(context.Background()); err != nil {
			t.Fatalf("re-Init: %v", err)
		}
		if !slices.Equal(op.revToFwd, snapshot) {
			t.Fatalf("dir %v: second Init produced %v, want the identical %v", dir, op.revToFwd, snapshot)
		}
		if &op.revToFwd[0] != &first[0] {
			t.Fatalf("dir %v: the second Init REBUILT the table over the same CSR pair", dir)
		}
	}
}

func TestVarLengthExpandInit_RevToFwdOnceAndCountersPerInit(t *testing.T) {
	t.Parallel()
	g := biTestGraph{5, [][2]int{{0, 1}, {0, 1}, {1, 2}, {2, 3}, {3, 1}, {4, 4}, {3, 4}}}
	fwd, rev := g.csrPair()
	for _, dir := range []Direction{DirIn, DirBoth} {
		in := &memoRowsInput{rows: []Row{{expr.IntegerValue(1)}}}
		op := NewVarLengthExpand(in, StaticAdjacency(fwd, rev, nil), &VarLengthConfig{
			Direction: dir, MinHops: 1, MaxHops: 3,
		})
		if err := op.Init(context.Background()); err != nil {
			t.Fatalf("Init: %v", err)
		}
		first := op.revToFwd
		snapshot := slices.Clone(first)
		if rows := drainCopy(t, op); len(rows) == 0 {
			t.Fatalf("dir %v: the fixture produced no path, so the counters below prove nothing", dir)
		}
		spent := op.totalEdgesVisited
		if spent == 0 || op.edgesVisited == 0 {
			t.Fatalf("dir %v: no traversal was charged (edges=%d total=%d)", dir, op.edgesVisited, spent)
		}
		if err := op.Init(context.Background()); err != nil {
			t.Fatalf("re-Init: %v", err)
		}
		if &op.revToFwd[0] != &first[0] || !slices.Equal(op.revToFwd, snapshot) {
			t.Fatalf("dir %v: the second Init rebuilt or changed the table", dir)
		}
		// The #1478 contract: both run counters restart at every Init, and the
		// lifetime figure carries the outgoing run forward (rmp #2720).
		if op.edgesVisited != 0 || op.totalEdgesVisited != 0 {
			t.Fatalf("dir %v: counters not reset by Init: edges=%d total=%d", dir, op.edgesVisited, op.totalEdgesVisited)
		}
		if op.edgesTraversedPrior != spent {
			t.Fatalf("dir %v: lifetime accumulator %d, want the first run's %d", dir, op.edgesTraversedPrior, spent)
		}
	}
}

// TestRevToFwdMemo_CorrelatedRowsIdenticalToPerInitBuild is the differential:
// every fixture shape, both reverse-reading directions, one source per outer
// row, rows compared in order. The adjacency source alternates between two CSR
// pairs from one outer row to the next, the case a once-only flag would get
// wrong, so the memo is also proven to rebuild when the pair changes.
func TestRevToFwdMemo_CorrelatedRowsIdenticalToPerInitBuild(t *testing.T) {
	t.Parallel()
	cases := biGraphCases(t)
	for ci, gc := range cases {
		other := cases[(ci+1)%len(cases)].g
		f1, r1 := gc.g.csrPair()
		f2, r2 := other.csrPair()
		n := max(gc.g.n, other.n)
		for _, dir := range []Direction{DirIn, DirBoth} {
			run := func(rebuildEveryInit bool) (vle, asp []Row) {
				calls := 0
				src := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) {
					calls++
					if calls%3 == 0 {
						return f2, r2, RelTypeAdmit{}
					}
					return f1, r1, RelTypeAdmit{}
				}
				vin := &memoRowsInput{}
				v := NewVarLengthExpand(vin, src, &VarLengthConfig{Direction: dir, MinHops: 1, MaxHops: 3})
				ain := &memoRowsInput{}
				a := NewAllShortestPaths(ain, src, dir, 0, 1)
				for s := 0; s < n; s++ {
					vin.rows = []Row{{expr.IntegerValue(int64(s))}}
					if rebuildEveryInit {
						v.revMemo = revToFwdMemo{}
					}
					if err := v.Init(context.Background()); err != nil {
						t.Fatalf("VLE Init: %v", err)
					}
					vle = append(vle, drainCopy(t, v)...)
					ain.rows = ain.rows[:0]
					for d := 0; d < n; d++ {
						ain.rows = append(ain.rows, Row{expr.IntegerValue(int64(s)), expr.IntegerValue(int64(d))})
					}
					if rebuildEveryInit {
						a.revMemo = revToFwdMemo{}
					}
					if err := a.Init(context.Background()); err != nil {
						t.Fatalf("ASP Init: %v", err)
					}
					asp = append(asp, drainCopy(t, a)...)
				}
				return vle, asp
			}
			wantV, wantA := run(true)
			gotV, gotA := run(false)
			if len(wantV) == 0 {
				t.Fatalf("%s dir %v: the fixture produced no variable-length row", gc.name, dir)
			}
			if !reflect.DeepEqual(gotV, wantV) {
				t.Fatalf("%s dir %v: VarLengthExpand rows differ from the per-Init build:\n got %v\nwant %v", gc.name, dir, gotV, wantV)
			}
			if !reflect.DeepEqual(gotA, wantA) {
				t.Fatalf("%s dir %v: AllShortestPaths rows differ from the per-Init build:\n got %v\nwant %v", gc.name, dir, gotA, wantA)
			}
		}
	}
}
