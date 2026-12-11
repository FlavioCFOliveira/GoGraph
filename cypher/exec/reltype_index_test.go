package exec

// reltype_index_test.go — the type index (rmp #3332) and the per-row boxing
// (rmp #3334) of Expand, against the full scan they replace.
//
// Layer: short.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// typedEdge is one arc of a test graph: its endpoints and its type code.
type typedEdge struct {
	src, dst int
	code     uint32
}

// buildTypedPair builds the forward CSR of edges with runs ordered by
// (destination, handle), its canonical transpose (the scatter csr.BuildReverse
// performs) and the forward type codes. Handles are the insertion order plus one.
func buildTypedPair(n int, edges []typedEdge) (fwd, rev *fakeCSR, codes []uint32) {
	type arc struct {
		src, dst int
		handle   uint64
		code     uint32
	}
	arcs := make([]arc, len(edges))
	for i, e := range edges {
		arcs[i] = arc{e.src, e.dst, uint64(i) + 1, e.code}
	}
	slices.SortFunc(arcs, func(a, b arc) int {
		if a.src != b.src {
			return a.src - b.src
		}
		if a.dst != b.dst {
			return a.dst - b.dst
		}
		return int(a.handle) - int(b.handle)
	})
	fwd = &fakeCSR{verts: make([]uint64, n+1), edges: make([]graph.NodeID, len(arcs)), handles: make([]uint64, len(arcs))}
	codes = make([]uint32, len(arcs))
	revCount := make([]uint64, n+1)
	for i, a := range arcs {
		fwd.verts[a.src+1]++
		fwd.edges[i] = graph.NodeID(a.dst)
		fwd.handles[i] = a.handle
		codes[i] = a.code
		revCount[a.dst+1]++
	}
	for u := 1; u <= n; u++ {
		fwd.verts[u] += fwd.verts[u-1]
		revCount[u] += revCount[u-1]
	}
	rev = &fakeCSR{verts: slices.Clone(revCount), edges: make([]graph.NodeID, len(arcs)), handles: make([]uint64, len(arcs))}
	next := slices.Clone(revCount[:n])
	for _, a := range arcs {
		p := next[a.dst]
		next[a.dst]++
		rev.edges[p] = graph.NodeID(a.src)
		rev.handles[p] = a.handle
	}
	return fwd, rev, codes
}

// typedFixture is a deterministic multigraph with a hub, parallel edges,
// self-loops, and a type code above 64 (the mask's high words).
func typedFixture() (fwd, rev *fakeCSR, col *RelTypeColumn) {
	const n = 40
	rng := rand.New(rand.NewPCG(3332, 1)) //nolint:gosec // deterministic test fixture, not security
	pick := []uint32{1, 2, 3, 71}
	var edges []typedEdge
	for i := 0; i < 300; i++ { // hub 0, out and in
		edges = append(edges,
			typedEdge{0, 1 + rng.IntN(n-1), pick[rng.IntN(len(pick))]},
			typedEdge{1 + rng.IntN(n-1), 0, pick[rng.IntN(len(pick))]})
	}
	for i := 0; i < 400; i++ {
		edges = append(edges, typedEdge{rng.IntN(n), rng.IntN(n), pick[rng.IntN(len(pick))]})
	}
	for i := 0; i < 5; i++ { // parallel edges and self-loops on the hub
		edges = append(edges, typedEdge{0, 7, 2}, typedEdge{0, 0, 1})
	}
	fwd, rev, codes := buildTypedPair(n, edges)
	return fwd, rev, NewRelTypeColumnFor(fwd, rev, codes, nil)
}

// sliceInput yields fixed rows; Init rewinds it.
type sliceInput struct {
	rows []Row
	i    int
}

func (s *sliceInput) Init(context.Context) error { s.i = 0; return nil }
func (s *sliceInput) Next(out *Row) (bool, error) {
	if s.i >= len(s.rows) {
		return false, nil
	}
	*out = s.rows[s.i]
	s.i++
	return true, nil
}
func (s *sliceInput) Close() error { return nil }

// drainRows runs op over in and renders every emitted row, in order, with the
// operator's slot counters.
func drainRows(t *testing.T, op *Expand) (rows []string, read, removed int64) {
	t.Helper()
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var r Row
	for {
		ok, err := op.Next(&r)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			break
		}
		rows = append(rows, fmt.Sprint(r))
	}
	return rows, op.storageAccesses(), op.rowsRemovedByFilter()
}

// TestBuildRelTypeIndex_StableTypeOrder pins the permutation's invariant: within
// every run, the permuted codes are non-decreasing and the offsets of one code
// ascend, and every offset appears exactly once.
func TestBuildRelTypeIndex_StableTypeOrder(t *testing.T) {
	t.Parallel()
	fwd, rev, col := typedFixture()
	idx := BuildRelTypeIndex(fwd, rev, col)
	if idx == nil || idx.revPerm == nil {
		t.Fatalf("index = %+v, want both permutations (the transpose is canonical)", idx)
	}
	for _, side := range []struct {
		name  string
		verts []uint64
		codes []uint32
		perm  []uint32
	}{
		{"forward", fwd.verts, col.fwdCodes, idx.fwdPerm},
		{"reverse", rev.verts, col.revCodes, idx.revPerm},
	} {
		for u := 0; u+1 < len(side.verts); u++ {
			s, e := side.verts[u], side.verts[u+1]
			seen := make([]bool, e-s)
			for i := s; i < e; i++ {
				off := side.perm[i]
				if seen[off] {
					t.Fatalf("%s run %d: offset %d twice", side.name, u, off)
				}
				seen[off] = true
				if i > s {
					prev, cur := side.codes[s+uint64(side.perm[i-1])], side.codes[s+uint64(off)]
					if cur < prev || (cur == prev && off < side.perm[i-1]) {
						t.Fatalf("%s run %d: perm index %d breaks (code, offset) order", side.name, u, i)
					}
				}
			}
		}
	}
	if got, want := idx.RelTypeIndexBytes(), int64(4*(len(fwd.edges)+len(rev.edges))); got != want {
		t.Fatalf("RelTypeIndexBytes = %d, want %d", got, want)
	}
}

// TestBuildRelTypeIndex_Declines pins the cases with no index: a multi-typed arc
// declines outright, and a reverse column that is not exact keeps the reverse
// direction on the full scan.
func TestBuildRelTypeIndex_Declines(t *testing.T) {
	t.Parallel()
	fwd, rev, codes := buildTypedPair(3, []typedEdge{{0, 1, 1}, {0, 2, 2}, {1, 2, 1}})
	multi := NewRelTypeColumnFor(fwd, rev, codes, map[uint64][]uint32{0: {2}})
	if idx := BuildRelTypeIndex(fwd, rev, multi); idx != nil {
		t.Fatal("a multi-typed arc was indexed")
	}
	revCodes := []uint32{1, relTypeUnknown, 2}
	inexact := NewRelTypeColumn(codes, revCodes, nil, nil)
	idx := BuildRelTypeIndex(fwd, rev, inexact)
	if idx == nil || idx.revPerm != nil {
		t.Fatalf("inexact reverse: index %+v, want a forward-only index", idx)
	}
	if BuildRelTypeIndex(nil, rev, inexact) != nil || BuildRelTypeIndex(fwd, rev, nil) != nil {
		t.Fatal("a nil argument was indexed")
	}
}

// TestExpandTyped_DifferentialVsFullScan is the correctness gate of rmp #3332:
// over every source, direction and accepted-type set — one type, two types
// merged, a type above LabelID 64, and a type no arc carries — the typed walk
// emits exactly the full scan's rows in the full scan's order, and on the hub it
// reads only the accepted arcs. The bound-destination seek is covered by a
// second column carrying each source's target.
func TestExpandTyped_DifferentialVsFullScan(t *testing.T) {
	t.Parallel()
	fwd, rev, col := typedFixture()
	idx := BuildRelTypeIndex(fwd, rev, col)
	src := func(_, _ CSRAdjacency, c *RelTypeColumn) *RelTypeIndex {
		if c != col {
			return nil
		}
		return idx
	}
	var plain, into []Row
	for u := 0; u+1 < len(fwd.verts); u++ {
		plain = append(plain, Row{expr.IntegerValue(u)})
		for _, d := range []int{7, 0, u} {
			into = append(into, Row{expr.IntegerValue(u), expr.IntegerValue(d)})
		}
	}
	accepts := map[string][]uint32{"one": {2}, "two": {1, 3}, "high": {71}, "three": {1, 2, 71}, "absent": {9}}
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		for name, codes := range accepts {
			for _, seek := range []bool{false, true} {
				t.Run(fmt.Sprintf("dir=%d/%s/into=%v", dir, name, seek), func(t *testing.T) {
					admit := col.Admit(codes)
					adj := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, admit }
					rows := plain
					if seek {
						rows = into
					}
					build := func(typed bool) *Expand {
						op := NewExpand(&sliceInput{rows: rows}, adj, ExpandConfig{Direction: dir, EdgeType: "x"})
						if seek {
							op.WithExpandInto(1)
						}
						if typed {
							op.WithRelTypeIndexSource(src)
						}
						return op
					}
					typedOp, scanOp := build(true), build(false)
					got, gotRead, gotRemoved := drainRows(t, typedOp)
					want, wantRead, _ := drainRows(t, scanOp)
					if !typedOp.RelTypeIndexServed() {
						t.Fatal("the typed operator did not walk the index")
					}
					if !slices.Equal(got, want) {
						t.Fatalf("typed rows differ from the full scan:\n typed: %v\n  scan: %v", got, want)
					}
					if gotRead > wantRead {
						t.Fatalf("typed walk read %d slots, the full scan %d", gotRead, wantRead)
					}
					if !seek && gotRead != int64(len(got))+gotRemoved {
						t.Fatalf("read %d != rows %d + removed %d", gotRead, len(got), gotRemoved)
					}
				})
			}
		}
	}
}

// TestExpandTyped_HubReadsOnlyItsType pins the acceptance criterion: a typed
// expand from the hub reads exactly the arcs of the accepted type, where the
// full scan reads the whole run.
func TestExpandTyped_HubReadsOnlyItsType(t *testing.T) {
	t.Parallel()
	fwd, rev, col := typedFixture()
	idx := BuildRelTypeIndex(fwd, rev, col)
	admit := col.Admit([]uint32{2})
	match := 0
	for p := fwd.verts[0]; p < fwd.verts[1]; p++ {
		if col.fwdCodes[p] == 2 {
			match++
		}
	}
	op := NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(0)}}},
		func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, admit },
		ExpandConfig{Direction: DirOut, EdgeType: "x"}).
		WithRelTypeIndexSource(func(CSRAdjacency, CSRAdjacency, *RelTypeColumn) *RelTypeIndex { return idx })
	rows, read, removed := drainRows(t, op)
	run := int(fwd.verts[1] - fwd.verts[0])
	if len(rows) != match || read != int64(match) || removed != 0 {
		t.Fatalf("hub: rows=%d read=%d removed=%d, want %d, %d, 0 (run of %d slots)",
			len(rows), read, removed, match, match, run)
	}
	if match == 0 || match >= run {
		t.Fatalf("fixture: %d of %d hub arcs match, so the test proves nothing", match, run)
	}
}

// TestExpand_BoxingPerRow pins the row path's boxing on the cells and on the
// allocation count.
//
// rmp #3334: the source id is boxed once per input row — every row of that input
// row carries the SAME source box (one data pointer) — a read edge cell is a box
// of its own per row, and an unread one is NULL. Every value is the plain
// conversion's. Every id is above 255, so each one needs a cell.
//
// rmp #3347 (and #3345, which made the same change in parallel): every id the
// row path emits is batch-boxed through [Expand.box], so a box is no longer one
// allocation. A drain of deg rows boxes cells = deg*perRow + 1 ids into cell
// arrays of idBoxMaxBatch, so it allocates between cells/idBoxMaxBatch arrays
// and one more, where the #3334 count was exactly cells.
func TestExpand_BoxingPerRow(t *testing.T) {
	const hub, deg = 300, 200
	edges := make([]typedEdge, deg)
	for i := range edges {
		edges[i] = typedEdge{hub, 1000 + i, 1}
	}
	fwd, rev, _ := buildTypedPair(1000+deg, edges)
	for i := range fwd.handles {
		fwd.handles[i] += 1 << 20
	}
	adj := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, RelTypeAdmit{} }
	dataPtr := func(v expr.Value) unsafe.Pointer {
		return (*ifaceWords)(unsafe.Pointer(&v)).data //nolint:gosec // reads the box's data word for an identity check
	}
	for _, tc := range []struct {
		unread bool
		perRow int
	}{{false, 2}, {true, 1}} {
		op := NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(hub)}}}, adj,
			ExpandConfig{Direction: DirOut, EdgeIDUnread: tc.unread})
		var r Row
		var rows []Row
		drain := func() {
			if err := op.Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			for {
				ok, err := op.Next(&r)
				if err != nil {
					t.Fatalf("Next: %v", err)
				}
				if !ok {
					return
				}
				if rows != nil {
					rows = append(rows, slices.Clone(r))
				}
			}
		}
		rows = make([]Row, 0, deg)
		drain() // size outBuf, and keep the rows of one drain
		if len(rows) != deg {
			t.Fatalf("unread=%v: %d rows, want %d", tc.unread, len(rows), deg)
		}
		edgeBoxes := make(map[unsafe.Pointer]bool, deg)
		for i, row := range rows {
			if row[1] != expr.IntegerValue(hub) || dataPtr(row[1]) != dataPtr(rows[0][1]) {
				t.Fatalf("unread=%v: row %d source cell %v is not the input row's one box", tc.unread, i, row[1])
			}
			if tc.unread {
				if row[2] != expr.Null {
					t.Fatalf("unread=%v: row %d edge cell %v, want NULL", tc.unread, i, row[2])
				}
			} else {
				if id, isInt := row[2].(expr.IntegerValue); !isInt || id < 256 {
					t.Fatalf("unread=%v: row %d edge cell %v, want a boxed id over 255", tc.unread, i, row[2])
				}
				edgeBoxes[dataPtr(row[2])] = true
			}
			if row[3] != expr.IntegerValue(1000+i) {
				t.Fatalf("unread=%v: row %d destination %v, want %d", tc.unread, i, row[3], 1000+i)
			}
		}
		if !tc.unread && len(edgeBoxes) != deg {
			t.Fatalf("unread=%v: %d distinct edge boxes over %d rows, want one each", tc.unread, len(edgeBoxes), deg)
		}
		rows = nil
		allocs := testing.AllocsPerRun(20, drain)
		cells := deg*tc.perRow + 1
		if lo, hi := float64(cells/idBoxMaxBatch), float64(cells/idBoxMaxBatch+1); allocs < lo || allocs > hi {
			t.Fatalf("unread=%v: %.0f allocations per %d-row drain (%d boxed ids), want %.0f..%.0f",
				tc.unread, allocs, deg, cells, lo, hi)
		}
	}
}

// TestExpand_UnreadEdgeCellIsNull pins what an unread relationship column holds.
func TestExpand_UnreadEdgeCellIsNull(t *testing.T) {
	t.Parallel()
	fwd, rev, _ := buildTypedPair(3, []typedEdge{{0, 1, 1}, {0, 2, 1}})
	adj := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, RelTypeAdmit{} }
	op := NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(0)}}}, adj,
		ExpandConfig{Direction: DirOut, EdgeIDUnread: true})
	rows, _, _ := drainRows(t, op)
	want := []string{fmt.Sprint(Row{expr.IntegerValue(0), expr.IntegerValue(0), expr.Null, expr.IntegerValue(1)}),
		fmt.Sprint(Row{expr.IntegerValue(0), expr.IntegerValue(0), expr.Null, expr.IntegerValue(2)})}
	if !slices.Equal(rows, want) {
		t.Fatalf("rows %v, want %v", rows, want)
	}
}
