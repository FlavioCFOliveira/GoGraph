package pagedcommit

// flush_internal_test.go — a pending edge carried across a snapshot move
// resolves its endpoints again (sprint decision D574; task 3445). The edge op
// resolves its endpoints at one op's snapshot and the edge is written at a
// later op's; a node deleted and committed in between must be resolved
// again (recreated, as an edge to an absent key creates it), never written
// to through the id read before the delete.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestFlush_CarriedEndpointDeletedMeanwhile drives one attempt by hand: the
// edge k→d begins (both endpoints resolved), another commit deletes d, the
// snapshot advances, the pending edge is flushed. The flush must resolve d
// again and commit the edge to a live d.
func TestFlush_CarriedEndpointDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g, err := paged.OpenInMemory[string, int64](ctx, paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	b, err := New(g)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.CommitOps(ctx, []txn.Op[string, int64]{{Kind: txn.OpAddNode, Src: "k"}, {Kind: txn.OpAddNode, Src: "d"}}); err != nil {
		t.Fatal(err)
	}
	other, err := New(g)
	if err != nil {
		t.Fatal(err)
	}
	a := &applier[string, int64]{g: g}
	var stale uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		a.reset(tx)
		if err := a.beginEdge(ctx, "k", "d", 3, 0); err != nil {
			return err
		}
		stale = a.pending.dst
		if err := other.CommitOps(context.Background(), []txn.Op[string, int64]{{Kind: txn.OpRemoveNode, Src: "d"}}); err != nil {
			t.Errorf("the interleaved delete: %v", err)
		}
		moved, err := tx.AdvanceSnapshot()
		if err != nil || !moved {
			t.Errorf("AdvanceSnapshot = %v, %v; want true, nil", moved, err)
		}
		clear(a.ids) // as apply does when the snapshot moved
		return a.flush(ctx)
	}); err != nil {
		t.Fatalf("the attempt with a carried endpoint deleted meanwhile: %v", err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	d, ok, err := tx.NodeID(ctx, "d")
	if err != nil || !ok {
		t.Fatalf("NodeID(d) = %v, %v; want the recreated node", ok, err)
	}
	k, _, err := tx.NodeID(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	rels, err := tx.View().RelsBetween(ctx, graph.NodeID(k), graph.NodeID(d))
	if err != nil || len(rels) != 1 {
		t.Fatalf("RelsBetween(k, d) = %d relationships, %v; want 1 (d %d, stale id %d)", len(rels), err, d, stale)
	}
}
