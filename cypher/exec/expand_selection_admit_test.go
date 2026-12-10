package exec

// expand_selection_admit_test.go — a slot reached through a type selection is
// not re-tested against the admission view (rmp #3354).
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// selectionAdmitPair has one node with long runs in both directions (served by
// type selections) and nodes whose runs are at most typedMinRun (full scans):
//
//	0 -> {1,2,3}   12 arcs, codes 2,3,71   (out-run of 12)
//	{1,2,3} -> 0   12 arcs, codes 2,71,3   (in-run of 12)
//	1 -> 2          3 arcs, code 2         (out-run of 1: 7, in-run of 2: 7)
func selectionAdmitPair() (fwd, rev *fakeCSR, col *RelTypeColumn) {
	var edges []typedEdge
	out, in := []uint32{2, 3, 71}, []uint32{2, 71, 3}
	for i := 0; i < 12; i++ {
		edges = append(edges, typedEdge{0, 1 + i%3, out[i%3]}, typedEdge{1 + i%3, 0, in[i%3]})
	}
	for i := 0; i < 3; i++ {
		edges = append(edges, typedEdge{1, 2, 2})
	}
	fwd, rev, codes := buildTypedPair(4, edges)
	return fwd, rev, NewRelTypeColumnFor(fwd, rev, codes, nil)
}

// drainInitialised drains an operator Init has already run on.
func drainInitialised(t *testing.T, op *Expand) []string {
	t.Helper()
	var rows []string
	var r Row
	for {
		ok, err := op.Next(&r)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			return rows
		}
		rows = append(rows, fmt.Sprint(r))
	}
}

// TestExpandTyped_SelectionSkipsAdmission pins the removed per-slot test: once
// Init has resolved the selection's accepted codes, the admission mask is
// cleared, so every per-slot type test that still runs rejects. A source served
// by a selection keeps every row, in order; a short run, which the cursor walks
// directly, is still tested and loses them all.
//
// It fails before rmp #3354, where the selected slots were re-tested and the
// long-run source emitted nothing too.
func TestExpandTyped_SelectionSkipsAdmission(t *testing.T) {
	t.Parallel()
	fwd, rev, col := selectionAdmitPair()
	idx := BuildRelTypeIndex(fwd, rev, col)
	if idx == nil || idx.revPerm == nil {
		t.Fatal("fixture: no forward and reverse type index")
	}
	isrc := func(CSRAdjacency, CSRAdjacency, *RelTypeColumn) *RelTypeIndex { return idx }
	admit := col.Admit([]uint32{2, 71})
	adj := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, admit }
	for _, tc := range []struct {
		dir   Direction
		short int64 // a source whose run in dir is at most typedMinRun
	}{{DirOut, 1}, {DirIn, 2}, {DirBoth, 1}} {
		t.Run(fmt.Sprintf("dir=%d", tc.dir), func(t *testing.T) {
			build := func(src int64) *Expand {
				return NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(src)}}}, adj,
					ExpandConfig{Direction: tc.dir, EdgeType: "x"}).WithRelTypeIndexSource(isrc)
			}
			for _, c := range []struct {
				src      int64
				selected bool
			}{{0, true}, {tc.short, false}} {
				want, _, _ := drainRows(t, build(c.src))
				if len(want) == 0 {
					t.Fatalf("source %d: no rows with the real mask, so the case proves nothing", c.src)
				}
				op := build(c.src)
				if err := op.Init(context.Background()); err != nil {
					t.Fatalf("Init: %v", err)
				}
				if !op.RelTypeIndexServed() {
					t.Fatal("the operator does not walk the type index")
				}
				op.admit.mask = RelTypeMask{} // any per-slot type test now rejects
				got := drainInitialised(t, op)
				switch {
				case c.selected && !slices.Equal(got, want):
					t.Fatalf("source %d (selection): rows %v, want %v — a selected slot was type-tested", c.src, got, want)
				case !c.selected && len(got) != 0:
					t.Fatalf("source %d (short run): rows %v, want none — the full scan lost its type test", c.src, got)
				}
			}
		})
	}
}
