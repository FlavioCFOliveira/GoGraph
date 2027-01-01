package undo_test

// rings_pace_3959_test.go — the commit-status rings while purge is slower than the
// writer (rmp #3959). One sequential writer, with no reader open, got 65,536
// transactions ahead of purge after about 118,000 commits; every ring was then full
// and the writer was refused.

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestRings_SequentialWriterWaitsForPurge: a writer without any reader is slowed down
// to the pace of purge before the rings are full. The undo of these writes is far
// below its budget, which alone slowed writers down before.
func TestRings_SequentialWriterWaitsForPurge(t *testing.T) {
	testfw.Begin(t)
	const streams, capacity = 2, 2 * mvcc.CommitRingSlots
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: streams})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	c := g.Components()
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
		id, err = tx.CreateNode(ctx, nil, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Purge needs longer for a transaction than the writer does.
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error { time.Sleep(200 * time.Microsecond); return nil })
	defer undo.SetPurgeLoadFault(c.Purger, nil)
	peak := uint64(0)
	for n := uint64(1); n <= 3*capacity; n++ {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			return tx.SetNodeProperty(ctx, id, "w", lpg.Int64Value(int64(n)))
		}); err != nil {
			t.Fatalf("write %d: %v; purge %+v", n, err, c.Purger.Stats())
		}
		peak = max(peak, n+1-min(n+1, c.Purger.Stats().Transactions))
	}
	if limit := uint64(capacity) * 9 / 10; peak >= limit {
		t.Errorf("the writer got %d transactions ahead of purge; the rings hold %d", peak, capacity)
	}
	if s := c.Status.Stats(); s.AcquireWaits != 0 {
		t.Errorf("the writer found every ring full %d times", s.AcquireWaits)
	}
}
