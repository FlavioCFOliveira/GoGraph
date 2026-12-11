package exec

// expand_perslot_test.go — the per-slot and per-row costs rmp #3347 removed from
// the row path of Expand, each against the path it replaced:
//
//   - the ids a row emits are batch-boxed ([Expand.box]) and stay value-identical
//     to the plain conversion, also when rows are retained across batches;
//   - the cyphermorphism cells are decoded once per input row, and the decoded
//     check admits exactly what [relColHolds] admits for every cell kind;
//   - an expand-into hop with a type index seeks the raw run instead of building
//     a type selection, with the full scan's rows in the full scan's order.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestExpand_BoxedCellsMatchPlainConversion drains rows spanning several box
// batches, retains every one, and checks each emitted id cell is == to the plain
// conversion of the id the adjacency holds — after the drain, so a batch reused
// or overwritten under a retained row would be caught.
func TestExpand_BoxedCellsMatchPlainConversion(t *testing.T) {
	t.Parallel()
	const hub, deg = 300, 3 * idBoxMaxBatch
	edges := make([]typedEdge, 0, 2*deg+2)
	for i := 0; i < deg; i++ {
		edges = append(edges, typedEdge{hub, 1000 + i, 1}, typedEdge{1000 + i, hub, 1})
	}
	edges = append(edges, typedEdge{hub, 5, 1}, typedEdge{5, hub, 1}) // a neighbour below 256
	fwd, rev, _ := buildTypedPair(1000+deg, edges)
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		for _, storedDir := range []bool{false, true} {
			t.Run(fmt.Sprintf("dir=%d/storedDir=%v", dir, storedDir), func(t *testing.T) {
				t.Parallel()
				const src = hub
				op := NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(src)}}},
					func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, RelTypeAdmit{} },
					ExpandConfig{Direction: dir, EmitStoredDir: storedDir})
				if err := op.Init(context.Background()); err != nil {
					t.Fatalf("Init: %v", err)
				}
				var kept []Row
				var want [][3]int64
				var r Row
				for {
					ok, err := op.Next(&r)
					if err != nil {
						t.Fatalf("Next: %v", err)
					}
					if !ok {
						break
					}
					kept = append(kept, slices.Clone(r))
					want = append(want, [3]int64{int64(r[1].(expr.IntegerValue)), int64(r[2].(expr.IntegerValue)), int64(r[3].(expr.IntegerValue))})
				}
				if len(kept) == 0 {
					t.Fatal("no rows emitted")
				}
				for i, row := range kept {
					for j, id := range want[i] {
						if row[1+j] != expr.Value(expr.IntegerValue(id)) {
							t.Fatalf("row %d cell %d = %#v, want %#v", i, 1+j, row[1+j], expr.IntegerValue(id))
						}
					}
					if row[1] != expr.Value(expr.IntegerValue(src)) {
						t.Fatalf("row %d source cell = %v, want %d", i, row[1], src)
					}
				}
			})
		}
	}
}

// relMorphismRows are the input rows of the cyphermorphism differential: the
// source id in column 0 and the sibling cells after it, over the given handles.
func relMorphismRows(handles []uint64) []Row {
	h := func(i int) expr.Value { return expr.IntegerValue(int64(handles[i])) }
	return []Row{
		{expr.IntegerValue(0), h(0), h(3)},                  // two bare ids
		{expr.IntegerValue(0), h(5), expr.IntegerValue(-1)}, // one bare id, one absent
		{expr.IntegerValue(0), expr.Null, h(1)},             // a NULL sibling
		{expr.IntegerValue(0), expr.ListValue{expr.IntegerValue(0), h(2), expr.IntegerValue(1), expr.BoolValue(false), h(4)}, h(6)}, // a variable-length path list
		{expr.IntegerValue(0), expr.RelationshipValue{ID: handles[7]}, h(0)},                                                        // a bound relationship
		{expr.IntegerValue(0), h(8)}, // a sibling column outside the row
	}
}

// TestExpand_RelMorphismDifferential is the correctness gate of the decoded
// check: over bare ids, a NULL, a path list, a bound relationship and a column
// outside the row, every direction emits exactly the rows of the unconstrained
// expansion that [relColHolds] — the check it replaces — admits, in order.
func TestExpand_RelMorphismDifferential(t *testing.T) {
	t.Parallel()
	var edges []typedEdge
	for i := 0; i < 12; i++ {
		edges = append(edges, typedEdge{0, 1 + i%5, 1}, typedEdge{1 + i%4, 0, 1})
	}
	fwd, rev, _ := buildTypedPair(8, edges)
	rows := relMorphismRows(fwd.handles)
	adj := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, RelTypeAdmit{} }
	relCols := []int{1, 2}
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		t.Run(fmt.Sprintf("dir=%d", dir), func(t *testing.T) {
			t.Parallel()
			got, _, _ := drainRows(t, NewExpand(&sliceInput{rows: rows}, adj,
				ExpandConfig{Direction: dir, RelCols: relCols}))
			// The oracle: the unconstrained expansion, filtered by relColHolds.
			free := NewExpand(&sliceInput{rows: rows}, adj, ExpandConfig{Direction: dir})
			if err := free.Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			var want []string
			var r Row
			for {
				ok, err := free.Next(&r)
				if err != nil {
					t.Fatalf("Next: %v", err)
				}
				if !ok {
					break
				}
				in := len(r) - 3
				edge := int64(r[in+1].(expr.IntegerValue))
				held := false
				for _, col := range relCols {
					if col < in && relColHolds(r[col], edge) {
						held = true
					}
				}
				if !held {
					want = append(want, fmt.Sprint(r))
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("rows differ from the relColHolds oracle:\n got: %v\nwant: %v", got, want)
			}
			if len(want) == 0 {
				t.Fatal("fixture admits nothing, so the test proves nothing")
			}
		})
	}
}

// TestExpand_RelMorphismDecodedOncePerRow pins the removed per-slot cost: an
// input row whose sibling cells are bare ids is decoded once, on its first
// check, and the next input row is decoded afresh; a row with any other cell
// stays on the boxed check.
func TestExpand_RelMorphismDecodedOncePerRow(t *testing.T) {
	t.Parallel()
	var edges []typedEdge
	for i := 0; i < 6; i++ {
		edges = append(edges, typedEdge{0, 1 + i, 1}, typedEdge{1, 2 + i, 1})
	}
	fwd, _, _ := buildTypedPair(8, edges)
	rows := []Row{
		{expr.IntegerValue(0), expr.IntegerValue(int64(fwd.handles[0])), expr.IntegerValue(77)},
		{expr.IntegerValue(1), expr.IntegerValue(int64(fwd.handles[8])), expr.IntegerValue(78)},
		{expr.IntegerValue(0), expr.Null, expr.IntegerValue(79)},
	}
	op := NewExpand(&sliceInput{rows: rows},
		func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, nil, RelTypeAdmit{} },
		ExpandConfig{Direction: DirOut, RelCols: []int{1, 2}})
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	wantState := []struct {
		state uint8
		ids   []int64
	}{
		{relIDsInts, []int64{int64(fwd.handles[0]), 77}},
		{relIDsInts, []int64{int64(fwd.handles[8]), 78}},
		{relIDsBoxed, nil},
	}
	var r Row
	for i, want := range wantState {
		if done, err := op.advanceInput(); err != nil || done {
			t.Fatalf("row %d: advanceInput done=%v err=%v", i, done, err)
		}
		if op.relIDsState != relIDsUnset {
			t.Fatalf("row %d: state %d before the first check, want unset", i, op.relIDsState)
		}
		for {
			if _, handled := op.tryFwdEdge(&r); !handled {
				break
			}
			if op.relIDsState != want.state {
				t.Fatalf("row %d: state %d, want %d", i, op.relIDsState, want.state)
			}
			if want.state == relIDsInts && !slices.Equal(op.relIDs, want.ids) {
				t.Fatalf("row %d: decoded %v, want %v", i, op.relIDs, want.ids)
			}
		}
	}
}

// TestExpandInto_TypedSeekSkipsSelection pins the removed per-input-row cost of
// an expand-into hop served by a type index: it seeks the raw run and builds no
// type selection, while the same hop without a bound destination does walk the
// selection — which proves the fixture reaches the typed path at all. Rows and
// order against the full scan are pinned by
// TestExpandTyped_DifferentialVsFullScan's into arm.
func TestExpandInto_TypedSeekSkipsSelection(t *testing.T) {
	t.Parallel()
	fwd, rev, col := typedFixture()
	idx := BuildRelTypeIndex(fwd, rev, col)
	admit := col.Admit([]uint32{2})
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		for _, into := range []bool{false, true} {
			op := NewExpand(&sliceInput{rows: []Row{{expr.IntegerValue(0), expr.IntegerValue(7)}}},
				func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) { return fwd, rev, admit },
				ExpandConfig{Direction: dir, EdgeType: "x"}).
				WithRelTypeIndexSource(func(CSRAdjacency, CSRAdjacency, *RelTypeColumn) *RelTypeIndex { return idx })
			if into {
				op.WithExpandInto(1)
			}
			if err := op.Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			if done, err := op.advanceInput(); err != nil || done {
				t.Fatalf("advanceInput done=%v err=%v", done, err)
			}
			wantFwd, wantRev := dir != DirIn, dir != DirOut
			if into {
				wantFwd, wantRev = false, false
			}
			if (op.fwdSel != nil) != wantFwd || (op.revSel != nil) != wantRev {
				t.Fatalf("dir=%d into=%v: fwdSel=%v revSel=%v, want selections fwd=%v rev=%v",
					dir, into, op.fwdSel != nil, op.revSel != nil, wantFwd, wantRev)
			}
		}
	}
}
