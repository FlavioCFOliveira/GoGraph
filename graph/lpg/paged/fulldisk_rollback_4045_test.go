package paged_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRollbackOnAFullDisk_4045: the rollback of a transaction larger than the page cache
// needs frames, and none is free while the disk is full. It stopped the store after 32
// attempts, some 33 s, for reads too. It must wait for as long as it takes, and end once
// there is space. The time of the test is that of a bubble.
func TestRollbackOnAFullDisk_4045(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
			&paged.Options{FS: fsys, Streams: 4, PageCacheBytes: paged.MinPageCacheBytes, CheckpointInterval: 100 * time.Hour, CheckpointWALBytes: 1 << 40})
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		put := func(tx *paged.Tx[int, float64], k int, c string) error {
			id, _, err := tx.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat(c, 12000)))
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { return put(tx, 0, "a") }); err != nil {
			t.Fatal(err)
		}
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 1
		for ; n <= 300; n++ {
			if err := put(tx, n, "b"); err != nil {
				t.Fatal(err)
			}
		}
		fsys.full.Store(true)
		for err == nil {
			err = put(tx, n, "b")
			n++
		}
		if !errors.Is(err, store.ErrDiskFull) {
			t.Fatalf("a write on the full disk = %v", err)
		}
		pool := g.Components().Rollback
		before := pool.Stats()
		done := make(chan error, 1)
		go func() { done <- tx.Rollback(ctx) }()
		time.Sleep(10 * time.Minute)
		if err := pool.Err(); err != nil {
			t.Fatalf("the store has stopped: %v", err)
		}
		if s := pool.Stats(); s.Completed != before.Completed || s.Retries-before.Retries < 100 {
			t.Fatalf("%+v after %+v: the rollback did not wait for the disk, so the test proves nothing", s, before)
		}
		fsys.full.Store(false)
		time.Sleep(time.Minute)
		if s := pool.Stats(); s.Completed != before.Completed+1 {
			t.Errorf("%+v: the rollback has not ended a minute after there is space", s)
		}
		if err := <-done; err != nil && !errors.Is(err, store.ErrDiskFull) {
			t.Errorf("Rollback = %v", err)
		}
		err = g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			if _, ok, err := tx.NodeID(ctx, 1); ok || err != nil {
				t.Errorf("node 1 of the transaction rolled back: %v, %v", ok, err)
			}
			if _, ok, err := tx.NodeID(ctx, 0); !ok || err != nil {
				t.Errorf("node 0, which was committed: %v, %v", ok, err)
			}
			return put(tx, 1, "c")
		})
		if err != nil {
			t.Errorf("a write after the rollback: %v", err)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	})
}

// TestNoUndoStreamNamesTheFullDisk: a rollback that waits for a full disk holds its undo stream.
// A new writer that finds no stream says so, with the error of the disk (rmp #4054).
func TestNoUndoStreamNamesTheFullDisk(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
			&paged.Options{FS: fsys, Streams: 1, PageCacheBytes: paged.MinPageCacheBytes, CheckpointInterval: 100 * time.Hour, CheckpointWALBytes: 1 << 40})
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		put := func(tx *paged.Tx[int, float64], k int, c string) error {
			id, _, err := tx.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat(c, 12000)))
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { return put(tx, 0, "a") }); err != nil {
			t.Fatal(err)
		}
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 1
		for ; n <= 300; n++ {
			if err := put(tx, n, "b"); err != nil {
				t.Fatal(err)
			}
		}
		fsys.full.Store(true)
		for err == nil {
			err = put(tx, n, "b")
			n++
		}
		if !errors.Is(err, store.ErrDiskFull) {
			t.Fatalf("a write on the full disk = %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- tx.Rollback(ctx) }()
		time.Sleep(time.Minute)
		write := func() error {
			return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
				_, err := tx.CreateNode(ctx, []string{"X"}, nil)
				return err
			})
		}
		if err := write(); !errors.Is(err, mvcc.ErrNoUndoStream) || !errors.Is(err, store.ErrDiskFull) {
			t.Errorf("a write while the rollback waits = %v, want ErrNoUndoStream and ErrDiskFull", err)
		}
		fsys.full.Store(false)
		time.Sleep(time.Minute)
		if err := <-done; err != nil && !errors.Is(err, store.ErrDiskFull) {
			t.Errorf("Rollback = %v", err)
		}
		if err := g.Components().Rollback.Retrying(); err != nil {
			t.Errorf("a rollback still reports %v after it ended", err)
		}
		if err := write(); err != nil {
			t.Errorf("a write after the rollback: %v", err)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	})
}

// TestRollbackDeadlineOnAFullDisk_4045: a rollback whose context ends while it waits for a
// page frame goes on in the background from the same step. It took the end of the wait for
// an undo file that cannot grow, and went on without the record that lets purge remove the
// entry of an index.
func TestRollbackDeadlineOnAFullDisk_4045(t *testing.T) {
	testfw.Begin(t)
	skipped := &countOne{name: "index.undone.unrecorded"}
	metrics.SetBackend(skipped)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	dir := filepath.Join(t.TempDir(), "s")
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
			&paged.Options{FS: fsys, Streams: 4, PageCacheBytes: paged.MinPageCacheBytes, CheckpointInterval: 100 * time.Hour, CheckpointWALBytes: 1 << 40})
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "q", Token: "X", PropKey: "q", Entity: record.SchemaNodes, Kind: 2}); err != nil {
			t.Fatal(err)
		}
		put := func(ctx context.Context, tx *paged.Tx[int, float64], k, n int) error {
			id, _, err := tx.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			if _, err := tx.AddLabel(ctx, id, "X"); err != nil {
				return err
			}
			if err := tx.SetNodeProperty(ctx, id, "q", value.Int64Value(int64(n))); err != nil {
				return err
			}
			return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat("x", 6000+n%7)))
		}
		const nodes = 200
		for k := range nodes {
			if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { return put(ctx, tx, k, k) }); err != nil {
				t.Fatal(err)
			}
		}
		pool, handed := g.Components().Rollback, 0
		for round := range 12 {
			before := pool.Stats().Completed
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for k := range nodes {
				if err := put(ctx, tx, k, 100000+1000*round+k); err != nil {
					t.Fatal(err)
				}
			}
			fsys.full.Store(true)
			for k := 0; k < nodes && err == nil; k++ { // no frame stays clean
				err = put(ctx, tx, k, 7)
			}
			rctx, cancel := context.WithTimeout(ctx, time.Duration(20+15*round)*time.Millisecond)
			if tx.Rollback(rctx) != nil {
				handed++
			}
			cancel()
			fsys.full.Store(false)
			time.Sleep(time.Minute)
			if pool.Stats().Completed == before {
				t.Fatalf("round %d: the rollback has not ended: %+v, %v", round, pool.Stats(), pool.Err())
			}
		}
		if handed == 0 {
			t.Error("no rollback met its deadline, so the test proves nothing")
		}
		if n := skipped.n.Load(); n != 0 {
			t.Errorf("%d index entries left without a record, although the disk had space again", n)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	})
}

// TestStoppedStoreIsIdle_4045: once a store has stopped, its page cache writes nothing. The
// evictor and the write-back handed the dirty frames to each other without end, and kept two
// processors busy until the store was closed.
func TestStoppedStoreIsIdle_4045(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
	o, err := store.OpenPagedCtx(ctx, filepath.Join(t.TempDir(), "s"), store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
		&paged.Options{FS: fsys, Streams: 4, PageCacheBytes: paged.MinPageCacheBytes, CheckpointInterval: time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.CloseCtx(ctx) }() // the cause of the stop
	g := o.Paged()
	put := func(k int) error {
		return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			id, _, err := tx.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat("x", 12000)))
		})
	}
	fsys.full.Store(true) // no frame stays clean
	for k := 0; err == nil; k++ {
		err = put(k)
	}
	c := g.Components()
	stop := errors.New("the disk is gone")
	_ = c.Pager.Fail(stop) // reported by every later call
	fsys.full.Store(false)
	time.Sleep(300 * time.Millisecond) // past the pause of the writes
	if err := put(0); !errors.Is(err, stop) {
		t.Errorf("a write to a stopped store = %v, want the cause", err)
	}
	before := c.Evictor.Stats().Passes
	time.Sleep(200 * time.Millisecond)
	if n := c.Evictor.Stats().Passes - before; n > 10 {
		t.Errorf("%d passes of the evictor in 200 ms of a stopped store", n)
	}
}

// TestCheckpointsPauseOnAFullDisk_4056: a due checkpoint that fails is not tried again at
// every poll, because each try makes the log grow faster; once there is space one succeeds.
func TestCheckpointsPauseOnAFullDisk_4056(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
			&paged.Options{FS: fsys, Streams: 4, PageCacheBytes: 16 << 20, CheckpointInterval: 100 * time.Hour, CheckpointWALBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		n := 0
		write := func(d time.Duration) (logged int64) {
			t.Helper()
			from := g.Components().WAL.InsertPos()
			for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				n++
				if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
					id, _, err := tx.MergeNode(ctx, n%500)
					if err != nil {
						return err
					}
					return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat("x", 300)+string(rune('a'+n%26))))
				}); err != nil {
					t.Fatal(err)
				}
			}
			return g.Components().WAL.InsertPos() - from
		}
		write(20 * time.Second)
		room := write(time.Minute)
		ckpt := g.Components().Checkpoint
		if ckpt.Stats().Checkpoints == 0 {
			t.Fatal("no checkpoint was due, so the test proves nothing")
		}
		fsys.full.Store(true)
		write(20 * time.Second) // until one is due
		before := ckpt.Stats()
		full := write(time.Minute)
		s := ckpt.Stats()
		if tries := s.Failures - before.Failures; tries < 4 || tries > 20 {
			t.Errorf("%d checkpoints tried in a minute without space, want 4 to 20", tries)
		}
		if full > 2*room {
			t.Errorf("the log grew by %d bytes in a minute without space, by %d in one with it", full, room)
		}
		fsys.full.Store(false)
		write(11 * time.Second)
		if s := ckpt.Stats(); s.Checkpoints == before.Checkpoints || ckpt.Failing() != nil {
			t.Errorf("no checkpoint within 11 s of the space: %+v", s)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	})
}

// countOne is a metrics backend that keeps the sum of one counter.
type countOne struct {
	name string
	n    atomic.Uint64
}

func (c *countOne) IncCounter(name string, delta uint64) {
	if name == c.name {
		c.n.Add(delta)
	}
}
func (*countOne) ObserveLatency(string, time.Duration) {}
func (*countOne) SetGauge(string, float64)             {}
