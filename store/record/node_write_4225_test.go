package record_test

// node_write_4225_test.go — a write of a node reads its version once and compares it under the latch
// (rmp #4225). Layer: short.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// reads4225 runs fn and returns how often it read the body of each of the nodes ids, which lies in a run: a read of a
// version copies the run. first, when not nil, runs once, right after the first such read; its own reads do not
// count.
func reads4225(t *testing.T, g *graph3940, ids []uint64, first func(), fn func()) []int {
	t.Helper()
	n, busy := make([]int, len(ids)), false
	nodes := g.Components().Nodes
	record.SetOnRunCopy(nodes, func(id uint64, copied bool) {
		i := slices.Index(ids, id)
		if !copied || busy || i < 0 {
			return
		}
		n[i]++
		if f := first; f != nil {
			first, busy = nil, true
			f()
			busy = false
		}
	})
	defer record.SetOnRunCopy(nodes, nil)
	fn()
	return n
}

// prop4225 returns property p of node id as a new transaction sees it.
func prop4225(ctx context.Context, t *testing.T, g *graph3940, id uint64) string {
	t.Helper()
	v, err := g.View(ctx)
	must3940(t, err)
	rv := v.(*paged.ReadView[int, float64])
	defer rv.Close()
	p, ok, err := rv.NodePropertyOf(ctx, graph.NodeID(id), "p")
	must3940(t, err)
	s, isText := p.String()
	if !ok || !isText {
		t.Fatalf("node %d has no text p", id)
	}
	return s
}

// TestPropertySetReadsTheNodeOnce_4225: a set of a property, to a value of the same length, to another one, and of a new
// property, reads the version once, and so does the removal of a property.
func TestPropertySetReadsTheNodeOnce_4225(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	for _, tc := range []struct {
		name string
		fn   func(tx *tx3940, id uint64) error
	}{
		{"same length", func(tx *tx3940, id uint64) error { return set3940(ctx, id, "p", rolledBack3940)(tx) }},
		{"another length", func(tx *tx3940, id uint64) error { return set3940(ctx, id, "p", shorter3940)(tx) }},
		{"a new property", func(tx *tx3940, id uint64) error { return tx.SetNodeProperty(ctx, id, "q", value.Int64Value(1)) }},
		{"no property", func(tx *tx3940, id uint64) error { _, err := tx.RemoveNodeProperty(ctx, id, "p"); return err }},
	} {
		id := node3940(ctx, t, g)
		commit3940(ctx, t, g, func(tx *tx3940) error {
			if n := reads4225(t, g, []uint64{id}, nil, func() { must3940(t, tc.fn(tx, id)) }); n[0] != 1 {
				t.Errorf("%s: %d reads of the node, want 1", tc.name, n[0])
			}
			return nil
		})
	}
}

// TestRelationshipReadsEachEndOnce_4225: a relationship whose ends hold their entries themselves reads each end once for its
// adjacency. One read more of each end is for the counters by label, which are not part of the rule.
func TestRelationshipReadsEachEndOnce_4225(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	a, b := node3940(ctx, t, g), node3940(ctx, t, g)
	var rel uint64
	for i := range 3 {
		commit3940(ctx, t, g, func(tx *tx3940) error {
			n := reads4225(t, g, []uint64{a, b}, nil, func() {
				var err error
				rel, err = tx.CreateRel(ctx, a, b, "T", 1, nil)
				must3940(t, err)
			})
			if n[0] > 2 || n[1] > 2 || n[0] == 0 || n[1] == 0 {
				t.Errorf("relationship %d: %v reads of its ends, want 1 each for the adjacency and at most 1 for the counters", i, n)
			}
			return nil
		})
	}
	// The weight copy of a relationship is in both ends; its change touches no counter.
	commit3940(ctx, t, g, func(tx *tx3940) error {
		if n := reads4225(t, g, []uint64{a, b}, nil, func() { must3940(t, tx.SetRelWeight(ctx, rel, 7)) }); n[0] != 1 || n[1] != 1 {
			t.Errorf("a change of the weight: %v reads of the ends, want 1 each", n)
		}
		return nil
	})
}

// TestWriterMeetsAnotherWriter_4225: another transaction commits a change of the node, or rolls one back, after the
// writer has read it. The writer reads the node again. It is refused where the node changed, and its change is made over the
// committed version where the other one was rolled back.
func TestWriterMeetsAnotherWriter_4225(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	other := func(t *testing.T, id uint64, v string) func() {
		return func() { commit3940(ctx, t, g, set3940(ctx, id, "p", v)) }
	}
	for _, v := range []string{rolledBack3940, shorter3940} {
		id := node3940(ctx, t, g)
		tx, err := g.Begin(ctx)
		must3940(t, err)
		n := reads4225(t, g, []uint64{id}, other(t, id, v), func() { err = set3940(ctx, id, "p", committed3940)(tx) })
		if !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Errorf("the second writer of a node: %v, want a conflict", err)
		}
		if n[0] != 2 {
			t.Errorf("%d reads of a node that changed after the first, want 2", n[0])
		}
		must3940(t, tx.Rollback(ctx))
		if got := prop4225(ctx, t, g, id); got != v {
			t.Errorf("the node has %.5q (%d bytes), want the value of the first writer", got, len(got))
		}
	}

	id := node3940(ctx, t, g)
	rolledBack := func() {
		must3940(t, begin3940(ctx, t, g, set3940(ctx, id, "p", rolledBack3940)).Rollback(ctx))
	}
	commit3940(ctx, t, g, func(tx *tx3940) error {
		reads4225(t, g, []uint64{id}, rolledBack, func() { must3940(t, tx.SetNodeProperty(ctx, id, "q", value.Int64Value(3))) })
		return nil
	})
	if got := prop4225(ctx, t, g, id); got != committed3940 {
		t.Errorf("the node has %.5q (%d bytes): the value of a transaction that was rolled back", got, len(got))
	}
}

// TestAdjacencyMeetsAnotherWriter_4225: the same for the end of a relationship.
func TestAdjacencyMeetsAnotherWriter_4225(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	a, b := node3940(ctx, t, g), node3940(ctx, t, g)
	var rel uint64
	commit3940(ctx, t, g, func(tx *tx3940) (err error) { rel, err = tx.CreateRel(ctx, a, b, "T", 1, nil); return err })
	tx, err := g.Begin(ctx)
	must3940(t, err)
	n := reads4225(t, g, []uint64{a}, func() { commit3940(ctx, t, g, set3940(ctx, a, "p", rolledBack3940)) }, func() {
		err = tx.SetRelWeight(ctx, rel, 9)
	})
	if !errors.Is(err, mvcc.ErrSerializationConflict) || n[0] != 2 {
		t.Errorf("a relationship of a node that another transaction changed: %v after %d reads, want a conflict after 2", err, n[0])
	}
	must3940(t, tx.Rollback(ctx))
	if got := prop4225(ctx, t, g, a); got != rolledBack3940 {
		t.Errorf("the node has %.5q, want the value of the first writer", got)
	}
}
