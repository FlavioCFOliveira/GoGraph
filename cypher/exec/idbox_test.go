package exec

// idbox_test.go — rmp #2211: the batch-boxed NodeIDs a scan emits are value-
// identical to the plain conversion, stay valid in rows retained past their
// batch, and cost less than one allocation per row.
//
// Layer: short.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// idBoxWalker yields the fixed ids start..start+n-1.
type idBoxWalker struct{ start, n int }

func (w idBoxWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	for i := range w.n {
		if !fn(graph.NodeID(w.start + i)) {
			return
		}
	}
}

func TestIDBoxer_ValueIdentity(t *testing.T) {
	var b idBoxer
	for _, id := range []int64{0, 1, 255, 256, 257, 1000, 1 << 40, 1<<53 + 1, -1, -300} {
		got := b.box(id)
		want := expr.Value(expr.IntegerValue(id))
		if got != want { // interface equality: same dynamic type and value
			t.Errorf("box(%d) = %#v, want %#v", id, got, want)
		}
		if iv, ok := got.(expr.IntegerValue); !ok || int64(iv) != id {
			t.Errorf("box(%d) type-asserts to (%v, %v)", id, iv, ok)
		}
		if got.Kind() != expr.KindInteger {
			t.Errorf("box(%d).Kind() = %v", id, got.Kind())
		}
		if !expr.Equivalent(got, want) || expr.EquivalentHash(got) != expr.EquivalentHash(want) {
			t.Errorf("box(%d) is not equivalent to the plain value", id)
		}
		// int/float comparison contract: an integer equals the float of the same
		// magnitude exactly when the plain integer does.
		f := expr.Value(expr.FloatValue(float64(id)))
		if expr.Equivalent(got, f) != expr.Equivalent(want, f) {
			t.Errorf("box(%d) compares to %v differently from the plain value", id, f)
		}
	}
}

// TestScan_RowsRetainedPastTheirBatch drains a scan of 1000 ids — 17 batches —
// keeping every emitted value, then checks each one. A batch reused or written
// after its values were handed out would surface here as a wrong id.
func TestScan_RowsRetainedPastTheirBatch(t *testing.T) {
	const start, n = 1000, 1000
	scan := NewAllNodesScan(idBoxWalker{start: start, n: n})
	if err := scan.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scan.Close() }()
	kept := make([]expr.Value, 0, n)
	var row Row
	for {
		ok, err := scan.Next(&row)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		kept = append(kept, row[0])
	}
	if len(kept) != n {
		t.Fatalf("scan emitted %d rows, want %d", len(kept), n)
	}
	seen := make(map[expr.Value]bool, n)
	for i, v := range kept {
		if v != expr.Value(expr.IntegerValue(start+i)) {
			t.Fatalf("retained row %d = %v, want %d", i, v, start+i)
		}
		seen[v] = true
	}
	if len(seen) != n {
		t.Errorf("retained values hash to %d distinct keys, want %d", len(seen), n)
	}
}

// TestScan_BatchBoxingAllocsPerRow is the allocation gate: a filtered scan that
// projects a scalar costs less than one allocation per row (it was exactly 1.0).
func TestScan_BatchBoxingAllocsPerRow(t *testing.T) {
	const rows = 512
	pred := func(Row) (expr.Value, error) { return expr.BoolValue(true), nil }
	first := ProjectionItem{Alias: "n", Eval: func(r Row) (expr.Value, error) { return r[0], nil }}
	allocs := testing.AllocsPerRun(20, func() {
		scan := NewAllNodesScan(idBoxWalker{start: 1000, n: rows})
		proj, err := NewProject(NewFilter(scan, pred), []ProjectionItem{first})
		if err != nil {
			t.Fatal(err)
		}
		if err := proj.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		var row Row
		for {
			ok, err := proj.Next(&row)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
		}
		_ = proj.Close()
	})
	if perRow := allocs / rows; perRow >= 1.0 {
		t.Errorf("%.3f allocs per row (%.0f per %d-row scan), want < 1.0", perRow, allocs, rows)
	} else {
		t.Logf("%.3f allocs per row (%.0f per %d-row scan)", perRow, allocs, rows)
	}
}
