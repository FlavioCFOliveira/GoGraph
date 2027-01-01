package paged_test

// long_reader_3959_test.go — writers beside snapshots that stay open (rmp #3959).
// A snapshot keeps the commit-status entries of every later transaction, and the rings
// hold 256 for each stream. A reader that can be revoked no longer stops the writers,
// and neither do more than mvcc.HorizonCapacity short ones.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// open3959 returns an in-memory store with one node, and a function that commits or
// rolls back one more change of it.
func open3959(t *testing.T, streams int) (*paged.Graph[int, float64], func(rollback bool) error) {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory[int, float64](ctx, paged.Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &paged.Options{Streams: streams})
	if err != nil {
		t.Fatal(err)
	}
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) (err error) { id, _, err = tx.MergeNode(ctx, 1); return err }); err != nil {
		t.Fatal(err)
	}
	n, undo := int64(0), errors.New("roll back")
	return g, func(rollback bool) error {
		n++
		err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			if err := tx.SetNodeProperty(ctx, id, "p", value.Int64Value(n)); err != nil {
				return err
			}
			if rollback {
				return undo
			}
			return nil
		})
		if errors.Is(err, undo) {
			return nil
		}
		return err
	}
}

func close3959(t *testing.T, g *paged.Graph[int, float64]) {
	t.Helper()
	if err := g.Close(t.Context()); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestRevocableReaderStopsNoWriter: the oldest reader that opted in to revocation is
// revoked before the rings are full, for committed and for rolled-back transactions.
func TestRevocableReaderStopsNoWriter(t *testing.T) {
	const streams = 2
	for _, rollback := range []bool{false, true} {
		name := "commits"
		if rollback {
			name = "rollbacks"
		}
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			g, write := open3959(t, streams)
			defer close3959(t, g)
			s := g.BeginRead()
			defer g.EndRead(s)
			g.MarkRevocable(s)
			for n := range 3 * streams * mvcc.CommitRingSlots {
				if err := write(rollback); err != nil {
					t.Fatalf("write %d beside a revocable reader: %v", n, err)
				}
			}
			if err := g.CheckSnapshot(s); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
				t.Errorf("CheckSnapshot of the reader = %v, want ErrSnapshotTooOld", err)
			}
		})
	}
}

// TestManySnapshotsStopNoWriter: more snapshots than the horizon has fixed slots are
// open at every moment, and each ends after as many commits. The entries they need fit
// the rings, so no writer may be refused.
func TestManySnapshotsStopNoWriter(t *testing.T) {
	testfw.Begin(t)
	const readers = mvcc.HorizonCapacity + 76
	g, write := open3959(t, 8) // 2,048 entries
	defer close3959(t, g)
	open := make([]*paged.Snapshot, readers)
	for i := range open {
		open[i] = g.BeginRead()
	}
	defer func() {
		for _, s := range open {
			g.EndRead(s)
		}
	}()
	for n := range 3 * 8 * mvcc.CommitRingSlots {
		if err := write(false); err != nil {
			t.Fatalf("write %d beside %d short snapshots: %v", n, readers, err)
		}
		g.EndRead(open[n%readers])
		open[n%readers] = g.BeginRead()
	}
}
