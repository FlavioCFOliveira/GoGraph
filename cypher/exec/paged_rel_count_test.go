package exec

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// A type whose counter no longer answers an old snapshot is counted from the
// relationship-type index at that snapshot; the other types keep their counter
// (rmp #3582).
func TestPagedRelCount_DeclinedCounterCountsByScan(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := lpgtest.StringFloat64(t)
	// Three relationships of T, one of them a loop, and two of U.
	for _, e := range [][3]string{{"a", "b", "T"}, {"b", "a", "T"}, {"a", "a", "T"}, {"a", "c", "U"}, {"c", "b", "U"}} {
		if err := g.AddEdgeLabeled(e[0], e[1], 1, e[2]); err != nil {
			t.Fatalf("add %v: %v", e, err)
		}
	}
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	ps, ok := g.ReadAt(snap).Paged().(PagedSource)
	if !ok {
		t.Fatal("the paged view does not implement PagedSource")
	}
	tok, found, err := ps.PagedTokens().Lookup(ctx, record.TokenRelType, "T")
	if err != nil || !found {
		t.Fatalf("type token: found=%v err=%v", found, err)
	}
	for commits := 0; ; commits++ {
		_, exact, err := ps.PagedKernel().Counts(ps.PagedSnapshot(), nil).Relationships(ctx, count.AnyLabel, tok, count.AnyLabel)
		if err != nil {
			t.Fatal(err)
		}
		if !exact {
			break
		}
		if commits == 2*count.CountDeltaLogMaxEntries {
			t.Fatalf("the counter still answers the snapshot after %d commits", commits)
		}
		if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
			return g.Writer(tx).AddEdgeLabeledWithProperty("a", "b", 1, "T", "p", lpg.Int64Value(1))
		}); err != nil {
			t.Fatalf("commit %d: %v", commits, err)
		}
	}
	for _, tc := range []struct {
		types      []string
		want, hits int64
	}{
		{[]string{"T"}, 3, 1 + 3},
		{[]string{"U"}, 2, 1},
		{[]string{"T", "U", "T", "Nope"}, 5, 2 + 3},
	} {
		op := NewPagedRelCount(ps, tc.types)
		for run := int64(1); run <= 2; run++ { // a second Init counts afresh
			if err := op.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			var row Row
			if ok, err := op.Next(&row); err != nil || !ok || fmt.Sprint(row) != fmt.Sprint(Row{expr.IntegerValue(tc.want)}) {
				t.Fatalf("%v: Next = %v, %v, row %v; want %d", tc.types, ok, err, row, tc.want)
			}
			if ok, err := op.Next(&row); ok || err != nil {
				t.Fatalf("%v: a second row: %v, %v", tc.types, ok, err)
			}
			if got := op.storageAccesses(); got != run*tc.hits {
				t.Fatalf("%v: storage accesses = %d after %d runs, want %d", tc.types, got, run, run*tc.hits)
			}
		}
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
