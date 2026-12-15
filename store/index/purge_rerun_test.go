package index_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// nextNoop is the record purger behind the index purger under test: the
// record side already ran (it is the background purger's).
type nextNoop struct{}

func (nextNoop) PurgeRecord(context.Context, undo.PurgeTx, *undo.Record) (undo.ReleasedID, error) {
	return undo.ReleasedID{}, nil
}

// TestIndexPurgeRerunAfterRecordPurge is the regression test of task 3480
// FINDING 5299. A restart re-walks a transaction T whose purge completed
// before the crash but whose stream head never advanced. The record purger of
// that first run cut the chain below T's version and freed the run of R's
// before-image V0; another record may own that run since. The index purger
// must not decode V0 then: it establishes that the head's chain no longer
// reaches R and does nothing. Before the fix it decoded V0 first and failed
// with "run does not belong to the record that references it", fail-stopping
// purge for the store's lifetime.
func TestIndexPurgeRerunAfterRecordPurge(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	c := g.Components()

	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("a", 200))}})
		return err
	})

	// A reader holds the horizon, so T is not purged before R is read.
	snap := g.BeginRead()
	// T grows the body past its run: the head moves to a new run and V0's run
	// is what T's purge frees.
	ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
		return tx.SetNodeProperty(ctx, id, "q", value.StringValue(strings.Repeat("b", 300)))
	})
	if err != nil {
		g.EndRead(snap)
		t.Fatalf("overwrite: %v", err)
	}
	var nb record.NodeBuffer
	nr, err := c.Nodes.Read(ctx, id, &nb)
	if err != nil {
		g.EndRead(snap)
		t.Fatalf("read head: %v", err)
	}
	var rb undo.ReadBuffer
	r, err := c.Undo.Read(ctx, nr.Slot.Header.UndoPtr, undo.Expect{Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id}, &rb)
	if err != nil {
		g.EndRead(snap)
		t.Fatalf("read T's undo record: %v", err)
	}
	rec := r
	rec.Image, rec.Key = slices.Clone(r.Image), slices.Clone(r.Key) // r aliases rb
	g.EndRead(snap)
	if rec.Flags&undo.FlagPurgeAction == 0 {
		t.Fatalf("T's overwrite carries no purge action (flags %#x): the body did not move", rec.Flags)
	}

	// The background purge runs T's record side: the chain is cut and V0's run
	// freed. A later node reuses the space.
	awaitPurged(t, g, ts)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("c", 200))}})
		return err
	})

	// The re-walk of T after a restart hands R to the index purger again.
	ix, err := index.NewPurger(c.Indexes, nextNoop{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.PurgeRecord(ctx, undo.PurgeTx{TxID: rec.TxID, CommitTS: ts, State: undo.TxCommitted}, &rec); err != nil {
		t.Fatalf("index purge re-run of a purged record: %v", err)
	}
	if st := ix.Stats(); st.Unreachable != 1 || st.Entries != 0 || st.Bits != 0 {
		t.Fatalf("re-run stats %+v: want the record unreachable and nothing removed", st)
	}
}
