package kernel_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Tests of the parts of a node that a cursor copies (rmp #4190). Layer: short.

// TestScanLeavesRelationships: a scan copies the labels and properties of the nodes it
// passes, and nothing else, until its caller asks one of them for its relationships; from the
// next one on it copies them whole. A cursor taken afresh begins again.
func TestScanLeavesRelationships(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	var ids []uint64
	const nodes, rels = 6, 9
	if _, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
		for i := range nodes {
			id, err := tx.CreateNode(ctx, []string{"L", "M"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for i, id := range ids {
			for j := range rels {
				if _, err := tx.CreateRel(ctx, id, ids[(i+j)%nodes], fmt.Sprintf("T%d", j%2), 1, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Rollback(ctx) }() // it reads only
	s, k := r.View().PagedSnapshot(), g.Kernel()

	direct, tied := k.RelTraversalCursor(), k.RelTraversalCursor()
	defer direct.Close()
	defer tied.Close()
	list := func(tc *kernel.RelTraversalCursor) (rels []uint64) {
		for tc.Next() {
			rels = append(rels, tc.RelID())
		}
		if err := tc.Err(); err != nil {
			t.Fatal(err)
		}
		return rels
	}
	for round, ask := range []int{nodes, 2, nodes} { // the node from which on the relationships are asked for
		c := k.NodeCursor()
		c.Scan(ctx, s, ids[0], 0)
		seen := 0
		for ; c.Next(); seen++ {
			if got, want := kernel.HoldsWholeNode(c), seen > ask; got != want {
				t.Errorf("round %d, node %d: whole version copied: %t, want %t", round, seen, got, want)
			}
			if labels, err := c.Labels(nil); err != nil || len(labels) != 2 {
				t.Errorf("labels %v, %v", labels, err)
			}
			if block, whole := c.PropBlock(); !whole || len(block) == 0 {
				t.Errorf("property block of %d bytes, %t", len(block), whole)
			}
			if seen < ask {
				continue
			}
			for _, types := range [][]uint32{nil, {relToken(t, g, "T1")}} {
				if err := c.Relationships(tied, record.Outgoing, types); err != nil {
					t.Fatal(err)
				}
				direct.Init(ctx, s, c.ID(), record.Outgoing, types)
				if got, want := list(tied), list(direct); !slices.Equal(got, want) || len(got) == 0 {
					t.Errorf("node %d, types %v: relationships %v, want %v", seen, types, got, want)
				}
			}
		}
		if err := c.Err(); err != nil || seen != nodes {
			t.Fatalf("%d nodes, %v", seen, err)
		}
		c.Close()
	}
}

func relToken(t *testing.T, g *pGraph, name string) uint32 {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(t.Context(), record.TokenRelType, name)
	if err != nil || !ok {
		t.Fatalf("type %s: %v, %v", name, ok, err)
	}
	return id
}

// TestPropertyCursorLabels: the property cursor gives the labels of the version whose
// properties it holds, none, inline or in a chain, at each snapshot, and refuses them when
// it did not read a node.
func TestPropertyCursorLabels(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	k := g.Kernel()
	pc, nc := k.PropertyCursor(), k.NodeCursor()
	defer pc.Close()
	defer nc.Close()
	refused := func(what string) {
		t.Helper()
		if l, err := pc.Labels(nil); !errors.Is(err, kernel.ErrNoPosition) || l != nil {
			t.Errorf("%s: labels %v, %v, want ErrNoPosition", what, l, err)
		}
	}
	refused("a new cursor")
	pc.Rewind()
	if pc.Next() {
		t.Error("a new cursor has a property")
	}
	var id, rel uint64
	if _, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) (err error) {
		if id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: value.Int64Value(1)}}); err == nil {
			rel, err = tx.CreateRel(ctx, id, id, "T", 1, nil)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	have := 0
	counts := []int{0, 3, record.MaxInlineLabels, record.MaxInlineLabels + 40, record.MaxInlineLabels + 50}
	readers := make([]*paged.Tx[string, int64], 0, len(counts))
	defer func() {
		for _, r := range readers {
			_ = r.Rollback(ctx) // it reads only
		}
	}()
	for _, n := range counts {
		if _, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
			for ; have < n; have++ {
				if _, err := tx.AddLabel(ctx, id, fmt.Sprintf("L%d", have)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		r, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		readers = append(readers, r)
	}
	for i, r := range readers {
		s := r.View().PagedSnapshot()
		if ok, err := nc.Single(ctx, s, id); err != nil || !ok {
			t.Fatal(ok, err)
		}
		want, err := nc.Labels(nil)
		if err != nil || len(want) != counts[i] {
			t.Fatalf("%d labels, want %d (%v)", len(want), counts[i], err)
		}
		if ok, err := pc.InitNode(ctx, s, id); err != nil || !ok {
			t.Fatal(ok, err)
		}
		for range 2 {
			if got, err := pc.Labels([]uint32{7}); err != nil || got[0] != 7 || !slices.Equal(got[1:], want) {
				t.Errorf("%d labels: %v, %v", counts[i], got, err)
			}
			seen := 0
			for pc.Next() { // the iteration does not lose them
				seen++
			}
			pc.Rewind()
			if seen != 1 || !pc.Next() || pc.Next() || pc.Err() != nil {
				t.Errorf("%d properties, and not the same after Rewind (%v)", seen, pc.Err())
			}
			pc.Rewind()
		}
	}
	s := readers[1].View().PagedSnapshot()
	if ok, err := pc.InitRel(ctx, s, rel); err != nil || !ok {
		t.Fatal(ok, err)
	}
	refused("a relationship")
	if ok, err := pc.InitNode(ctx, s, id+1000); err != nil || ok {
		t.Fatal(ok, err)
	}
	refused("an absent node")
	if err := nc.Properties(pc); err != nil {
		t.Fatal(err)
	}
	refused("positioned by a node cursor")
}
