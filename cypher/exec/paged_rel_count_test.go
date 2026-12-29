package exec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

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

// endsAtLook is a context that ends once it was looked at so many times.
type endsAtLook struct {
	context.Context //nolint:containedctx // it is a context
	left            int
}

func (c *endsAtLook) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

// A list of a hundred thousand types is counted in time linear in its length, looks at its
// context, and counts a type that is named twice once (rmp #4131).
func TestPagedRelCount_LongTypeList_4131(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := lpgtest.StringFloat64(t)
	for _, e := range [][3]string{{"a", "b", "T"}, {"b", "a", "T"}, {"a", "c", "U"}} {
		if err := g.AddEdgeLabeled(e[0], e[1], 1, e[2]); err != nil {
			t.Fatal(err)
		}
	}
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	ps, ok := g.ReadAt(snap).Paged().(PagedSource)
	if !ok {
		t.Fatal("the paged view does not implement PagedSource")
	}
	types := make([]string, 0, 100_004)
	types = append(types, "T")
	for i := range 100_000 {
		types = append(types, fmt.Sprintf("T%d", i))
	}
	types = append(types, "T", "U", "U")

	fastest := func(types []string) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 3 {
			op := NewPagedRelCount(ps, types)
			start := time.Now()
			if err := op.Init(ctx); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
			if types[len(types)-1] == "U" && op.count != 3 {
				t.Fatalf("count %d, want 3", op.count)
			}
		}
		return best
	}
	// Ten times the types take ten times the time, and took a hundred times.
	if few, many := fastest(types[:10_000]), fastest(types); many > 40*few {
		t.Errorf("10,000 types take %v and 100,000 take %v", few, many)
	}
	if err := NewPagedRelCount(ps, types).Init(&endsAtLook{ctx, 10}); !errors.Is(err, context.Canceled) {
		t.Errorf("Init under a context that ends on the way: %v", err)
	}
}
