package index_test

// Regression test of rmp #3755: after a restart, undo purge keyed every head
// of the previous incarnation 0 (absent from the commit-status table) and
// drained the streams one after another instead of in commit order. A node's
// delete, committed on a lower stream after a label removal committed on a
// higher one, was purged first: it cleared the slot, and the purge of the
// earlier removal then reached nothing and left the label's token-index bit
// and the property-index entry for ever (storage format §12.5, §12.6
// "removed by purge"; storecheck level 3 "no version of the entity carries
// the token").

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRestartPurgeKeepsCommitOrderAcrossStreams: a label removal (stream s1)
// and the delete of the same node committed after it (stream s0 < s1) are
// left unpurged by a read view and recovered from a crash image; purge after
// the restart removes the label's bit and the index entry the removal left.
func TestRestartPurgeKeepsCommitOrderAcrossStreams(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	base := t.TempDir()
	dir := filepath.Join(base, "db")
	o := openDisk(t, dir)
	g := o.Paged()
	createIndex(ctx, t, g, "ro", "L", "p", record.SchemaNodes, kindBTree)
	var id, other uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		if id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(1)}}); err != nil {
			return err
		}
		other, err = tx.CreateNode(ctx, nil, nil)
		return err
	})
	hold := view(ctx, t, g) // purge stays below both commits until the image is taken
	// The removal on a higher stream: a blocker holds the lowest free one.
	blocker, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) }) // ended already on the passing path
	if err := blocker.SetNodeProperty(ctx, other, "q", iv(1)); err != nil {
		t.Fatal(err)
	}
	var removal, del uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.RemoveLabel(ctx, id, "L")
		removal = tx.TxID()
		return err
	})
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		del = tx.TxID()
		return tx.DeleteNode(ctx, id)
	})
	if s0, s1 := mvcc.TxIDStream(del), mvcc.TxIDStream(removal); s0 >= s1 {
		t.Fatalf("delete on stream %d, removal on stream %d: the shape needs the later commit on the lower stream", s0, s1)
	}
	crash := filepath.Join(base, "crash")
	crashImage(t, o, dir, crash)
	hold.Close()
	closeDisk(t, o)

	r := openDisk(t, crash)
	defer closeDisk(t, r)
	rg := r.Paged()
	awaitPurged(t, rg, rg.Components().Clock.ReadTS())
	tok := labelToken(ctx, t, rg, "L")
	if bitOf(ctx, t, rg, tok, id) {
		t.Errorf("LABEL_INDEX bit of (L, %d) still set after purge: no version carries L", id)
	}
	ps := rg.Components().Indexes.Indexed(index.EntityNode, tok)
	if len(ps) != 1 {
		t.Fatalf("%d indexes on L after the restart, want 1", len(ps))
	}
	if rawEntry(ctx, t, rg, ps[0], iv(1), id) {
		t.Errorf("index entry (1, %d) still present after purge: no version holds p = 1", id)
	}
}
