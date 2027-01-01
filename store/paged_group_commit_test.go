package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestPagedGroupCommit_CoalescesFsyncs proves that concurrent committers of a
// durable paged store share WAL fsyncs (wal.Writer.SyncGroup's group commit)
// and that no commit is acknowledged before an fsync covers it (sprint 382
// task 3484, FINDING 5408).
//
// The fsync latency is fixed at 2 ms: coalescing exists only while a
// committer arrives during another's fsync, and the RAM drive's ~12 µs fsync
// removes that window (the FINDING's 239 fsyncs for 240 commits was measured
// there, under the race detector, with no latency). One writer pays one fsync
// per commit; eight writers must pay at most half as many, measured from the
// writer's own counter (wal.Writer.Stats().Syncs). With 2 ms fsyncs the
// leader/follower round gives about 0.26 fsyncs per commit at eight writers.
//
// Durability: inside each transaction the test reads the WAL insert position;
// the COMMIT record is appended after it, so once the commit returns the
// durable position must lie beyond it.
func TestPagedGroupCommit_CoalescesFsyncs(t *testing.T) {
	ctx := context.Background()
	const latency = 2 * time.Millisecond
	o, err := store.OpenPagedCtx[string, int64](ctx, t.TempDir(),
		store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{
			PageCacheBytes:     4 << 20,
			Streams:            16,
			CheckpointInterval: 1000 * time.Hour,
			CheckpointWALBytes: 1 << 40,
			SyncLatency:        wal.NewSyncLatency(1, latency, latency),
		})
	if err != nil {
		t.Fatalf("OpenPagedCtx: %v", err)
	}
	defer func() {
		if err := o.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	g, w := o.Paged(), o.WAL()
	create := func() error {
		var pos int64
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			_, err := tx.CreateNode(ctx, []string{"A"}, nil)
			pos = w.InsertPos()
			return err
		}); err != nil {
			return err
		}
		if d := w.DurablePos(); d <= pos {
			t.Errorf("commit acknowledged with the WAL durable to %d, not past its COMMIT record at or after %d", d, pos)
		}
		return nil
	}
	if err := create(); err != nil { // warm-up: first-write costs are not counted
		t.Fatal(err)
	}
	const commits = 240
	perCommit := func(writers int) float64 {
		before := w.Stats().Syncs
		var wg sync.WaitGroup
		for range writers {
			wg.Go(func() {
				for range commits / writers {
					if err := create(); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		wg.Wait()
		syncs := w.Stats().Syncs - before
		r := float64(syncs) / commits
		t.Logf("%d writers: %d commits, %d fsyncs => %.3f fsyncs/commit", writers, commits, syncs, r)
		return r
	}
	one := perCommit(1)
	eight := perCommit(8)
	if t.Failed() {
		return
	}
	if one < 0.99 {
		t.Fatalf("one writer made %.3f fsyncs per commit, want 1: a commit was acknowledged without its own fsync", one)
	}
	if eight > 0.5 {
		t.Fatalf("eight writers made %.3f fsyncs per commit, want at most 0.5: concurrent commits did not share fsyncs", eight)
	}
}
