package record_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestResolveRevokedReaderUndoReused is the regression test of task 3560
// (FINDING 5987 on task 3493): a revoked reader resolves a writer's stamp as
// invisible, and before it reads the writer's undo record purge forgets the
// writer and frees and reuses its undo page (Horizon.Oldest skips the revoked
// slot). The reader must get mvcc.ErrSnapshotTooOld, the undo store must stay
// healthy, and the next write must commit. Before the fix undo.Store.Read
// treated the stale pointer as corruption and fail-stopped the store.
//
// The window is opened deterministically by the chain-step hook between stamp
// resolution and the undo read; the hook returns only once the page holding
// the writer's undo record carries a new page sequence (freed and reused).
func TestResolveRevokedReaderUndoReused(t *testing.T) {
	ctx := context.Background()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}
	// One undo stream, so the filler writes reuse the freed page; automatic
	// revocation off, so the test revokes the reader at the chosen instant.
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 8 << 20, Streams: 1, UndoRetentionBytes: -1})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	c := g.Components()

	var a, b uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		if a, _, err = tx.CreateKeyedNode(ctx, 1, nil, nil); err != nil {
			return err
		}
		b, _, err = tx.CreateKeyedNode(ctx, 2, nil, nil)
		return err
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	set := func(id uint64, v int64) error {
		return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(v))
		})
	}

	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	g.MarkRevocable(s)
	snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()

	// T: the writer whose version of a is invisible to the reader.
	if err := set(a, 1); err != nil {
		t.Fatalf("write T: %v", err)
	}
	rec, err := c.Nodes.Read(ctx, a, new(record.NodeBuffer))
	if err != nil {
		t.Fatal(err)
	}
	h := rec.Slot.Header
	if h.UndoPtr.IsNull() {
		t.Fatal("T's version of a names no undo record")
	}
	page := h.UndoPtr.Page()

	var fired atomic.Bool
	record.SetBeforeUndoRead(c.Vis, func(tg record.Target) {
		if tg.Kind != undo.TargetNode || tg.ID != a || !fired.CompareAndSwap(false, true) {
			return
		}
		seq0 := undoPageSeq(ctx, t, c, page)
		if res, _ := c.Horizon.RevokeOldest(c.Clock.ReadTS()); res != mvcc.RevokeDone {
			t.Fatalf("RevokeOldest = %v, want %v", res, mvcc.RevokeDone)
		}
		deadline := time.Now().Add(30 * time.Second)
		for i := int64(0); undoPageSeq(ctx, t, c, page) == seq0; i++ {
			if time.Now().After(deadline) {
				t.Fatalf("undo page %d not reused after %d filler writes (purge %+v)", page, i, c.Purger.Stats())
			}
			if err := set(b, i); err != nil {
				t.Fatalf("filler write %d: %v", i, err)
			}
			c.Purger.Notify()
		}
	})
	t.Cleanup(func() { record.SetBeforeUndoRead(c.Vis, nil) })

	_, err = c.Vis.Resolve(ctx, h, record.Target{Kind: undo.TargetNode, ID: a}, snap, new(record.VisBuffer))
	if !fired.Load() {
		t.Fatal("the chain-step hook did not fire: the reader saw T's version")
	}
	if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Errorf("Resolve at the revoked snapshot: %v, want mvcc.ErrSnapshotTooOld", err)
	}
	if err := c.Undo.Err(); err != nil {
		t.Errorf("undo store failed by a revoked reader: %v", err)
	}
	if err := set(a, 2); err != nil {
		t.Errorf("write after the revoked read: %v", err)
	}
}

// TestResolveCorruptPointerNotRevokedFailsStop proves the fail-stop is kept
// for a reader that is not revoked: a version whose undo pointer names a
// record of another target fail-stops the undo store.
func TestResolveCorruptPointerNotRevokedFailsStop(t *testing.T) {
	ctx := context.Background()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 8 << 20, Streams: 1, UndoRetentionBytes: -1})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() { _ = g.Close(context.Background()) }) // the store is failed on purpose; Close reports it
	c := g.Components()

	var a, b uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		if a, _, err = tx.CreateKeyedNode(ctx, 1, nil, nil); err != nil {
			return err
		}
		b, _, err = tx.CreateKeyedNode(ctx, 2, nil, nil)
		return err
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	g.MarkRevocable(s)
	snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
	for _, id := range []uint64{a, b} {
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(1))
		}); err != nil {
			t.Fatal(err)
		}
	}
	ra, err := c.Nodes.Read(ctx, a, new(record.NodeBuffer))
	if err != nil {
		t.Fatal(err)
	}
	rb, err := c.Nodes.Read(ctx, b, new(record.NodeBuffer))
	if err != nil {
		t.Fatal(err)
	}
	h := ra.Slot.Header
	h.UndoPtr = rb.Slot.Header.UndoPtr // a's version names b's undo record

	_, err = c.Vis.Resolve(ctx, h, record.Target{Kind: undo.TargetNode, ID: a}, snap, new(record.VisBuffer))
	if !errors.Is(err, undo.ErrFailed) {
		t.Errorf("Resolve of a corrupt pointer by a live reader: %v, want undo.ErrFailed", err)
	}
	if err := c.Undo.Err(); !errors.Is(err, undo.ErrFailed) {
		t.Errorf("undo store after a corrupt pointer: %v, want failed", err)
	}
}

// undoPageSeq returns the page sequence in the header of undo page page,
// copied under the shared latch.
func undoPageSeq(ctx context.Context, t *testing.T, c *paged.Components, page uint64) uint64 {
	t.Helper()
	bind := pagecache.MakeBinding(uint8(pagefile.FileKindUndo), page)
	for {
		f, err := c.Pager.Fault(ctx, pagefile.FileKindUndo, page)
		if err != nil {
			t.Fatalf("fault undo page %d: %v", page, err)
		}
		ok, err := c.Frames.SharedAcquireBound(ctx, f, bind)
		if err != nil {
			t.Fatalf("latch undo page %d: %v", page, err)
		}
		if !ok {
			continue // rebound by eviction: fault again
		}
		var hdr [8]uint64
		c.Arena.CopyWords(f, 0, hdr[:])
		c.Frames.SharedRelease(f)
		return undo.DecodePageInfo(&hdr).Seq
	}
}
