package paged_test

// chain_rollback_race_test.go — a reader that walks a version chain while the
// transaction that wrote its two newest versions rolls back must not report
// corruption. The walk maps each version's stamp through the commit-status
// table separately, and the writer's status can move from ABORTING to ABORTED
// between the two lookups: before the fix the walk then saw an in-flight
// version over an aborted one and failed with "version chain out of order"
// (example 37 ladder row L01 at 64 writers, task 3488).

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func TestChainWalkDuringRollbackIsNotCorruption(t *testing.T) {
	t.Parallel()
	const (
		readers = 8
		// versions is how many statements of one writer version the node
		// per round: a longer chain keeps a reader's walk inside the
		// rollback's ABORTING-to-ABORTED step for longer.
		versions = 16
		// budget bounds the run; the old walk failed well inside it.
		budget = 5 * time.Second
	)
	ctx := t.Context()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"))
	defer mustCloseOpened(t, o)
	pg := o.Paged()
	id := d570Node(ctx, t, pg)
	tok, ok, err := pg.Tokens().Lookup(ctx, record.TokenPropKey, "x")
	if err != nil || !ok {
		t.Fatalf("token x: %v %v", ok, err)
	}

	var (
		stop     atomic.Bool
		reads    atomic.Int64
		firstErr atomic.Pointer[error]
		wg       sync.WaitGroup
	)
	for range readers {
		wg.Go(func() {
			pc := pg.Kernel().PropertyCursor()
			defer pc.Close()
			for !stop.Load() {
				// A registered snapshot, as every engine reader takes one: purge
				// frees the undo of a rolled-back writer once no registered
				// reader can still walk into it.
				snap := pg.BeginRead()
				s := mvcc.Snapshot{StartTS: snap.StartTS()}
				exists, err := pc.InitNode(ctx, s, id)
				if err == nil && exists {
					_, err = pc.Find(tok)
				}
				pg.EndRead(snap)
				if err != nil {
					firstErr.CompareAndSwap(nil, &err)
					return
				}
				reads.Add(1)
			}
		})
	}
	writerErr := func() error {
		deadline := time.Now().Add(budget)
		for i := 0; time.Now().Before(deadline); i++ {
			if firstErr.Load() != nil {
				return nil
			}
			tx, err := pg.Begin(ctx)
			if err != nil {
				return err
			}
			for v := range versions {
				if v > 0 {
					tx.NextStatement()
				}
				if err = tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(int64(i*versions+v+1))); err != nil {
					break
				}
			}
			if errors.Is(err, mvcc.ErrNoUndoStream) {
				// Backpressure: the aborted transactions' commit-status
				// entries are released by purge; wake it and run again.
				if rerr := tx.Rollback(context.WithoutCancel(ctx)); rerr != nil {
					return rerr
				}
				pg.Components().Purger.Notify()
				time.Sleep(time.Millisecond)
				continue
			}
			if err != nil {
				return errors.Join(err, tx.Rollback(context.WithoutCancel(ctx)))
			}
			if err := tx.Rollback(context.WithoutCancel(ctx)); err != nil {
				return err
			}
		}
		return nil
	}()
	stop.Store(true)
	wg.Wait()
	if writerErr != nil {
		t.Fatalf("writer: %v", writerErr)
	}
	if p := firstErr.Load(); p != nil {
		if errors.Is(*p, record.ErrCorrupt) {
			t.Fatalf("a reader walking the chain of a rolling-back writer reported corruption: %v", *p)
		}
		t.Fatalf("reader: %v", *p)
	}
	if reads.Load() == 0 {
		t.Fatal("no read completed: the test exercised nothing")
	}
}
