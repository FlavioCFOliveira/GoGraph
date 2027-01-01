package paged_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// atNewUndoPage is a metrics backend that calls do once, when a transaction has logged its new
// undo page and not yet its TXHDR. The goroutines of the store count too.
type atNewUndoPage struct{ do atomic.Pointer[func()] }

func (b *atNewUndoPage) IncCounter(name string, _ uint64) {
	if name != "undo.pages.allocated" {
		return
	}
	if do := b.do.Swap(nil); do != nil {
		(*do)()
	}
}
func (*atNewUndoPage) ObserveLatency(string, time.Duration) {}
func (*atNewUndoPage) SetGauge(string, float64)             {}

// TestCheckpointBeforeTxBegin takes a checkpoint between the first record of a transaction, the
// UNDO_PAGE_INIT of its new undo page, and the one with its TXHDR. The checkpoint does not list the
// transaction, which has written nothing. After a crash the transaction is still rolled back,
// as its TXHDR lies behind the capture. Not parallel: it installs the metrics backend of
// the process.
func TestCheckpointBeforeTxBegin(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	live, img := filepath.Join(t.TempDir(), "live"), filepath.Join(t.TempDir(), "img")
	open := func(dir string) *store.Opened[int, int64] {
		opts := smallPaged()
		opts.NoSync = true
		o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := open(live)
	g := o.Paged()
	commitKeyed(t, g, 1)

	// Each open transaction holds a stream; the first one on a new stream needs a page.
	hook, hit := &atNewUndoPage{}, uint64(0)
	metrics.SetBackend(hook)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	var open4 []*paged.Tx[int, int64]
	for k := 100; hit == 0 && len(open4) < 4; k++ {
		taken := false
		hook.do.Store(new(func() {
			taken = true
			if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Error(err)
			}
		}))
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		open4 = append(open4, tx)
		if _, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
		if taken {
			hit = tx.TxID()
		}
	}
	metrics.SetBackend(nil)
	if hit == 0 {
		t.Fatal("no transaction got a new undo page: the case is not tested")
	}
	if err := g.Components().WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(img, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	for _, tx := range open4 {
		if err := tx.Rollback(ctx); err != nil {
			t.Error(err)
		}
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}

	requireBetween(t, img, hit)
	o = open(img)
	defer func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	c := o.Paged().Components()
	found := false
	for _, e := range c.Recovery.Losers {
		found = found || e.TxID == hit
	}
	if !found || len(c.Recovery.Losers) != len(open4) {
		t.Errorf("recovery rolls back %+v, want the %d open transactions, %#x among them", c.Recovery.Losers, len(open4), hit)
	}
	for k := 100; k < 100+len(open4); k++ {
		if _, ok := nodeIDOf(t, o.Paged(), k); ok {
			t.Errorf("node %d of an unfinished transaction is there after the crash", k)
		}
	}
	if _, ok := nodeIDOf(t, o.Paged(), 1); !ok {
		t.Error("the committed node is gone")
	}
}

// requireBetween checks in the log of dir that the last checkpoint was captured between the
// UNDO_PAGE_INIT and the TXHDR of txid, and does not list it.
func requireBetween(t *testing.T, dir string, txid uint64) {
	t.Helper()
	lg, err := wal.OpenLogWithOptions(filepath.Join(dir, "wal"), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var initAt, beginAt, capture uint64
	listed := false
	for f := range lg.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case rv.Type() == wal.RecUndoPageInit && rv.TxID() == txid:
			initAt = f.Pos
		case rv.Type() == wal.RecWrite && rv.TxID() == txid && beginAt == 0: // it brings the TXHDR (rmp #4252)
			beginAt = f.Pos
		case rv.Type() == wal.RecCheckpoint:
			v, err := wal.DecodeCheckpointMain(rv.Main())
			if err != nil {
				t.Fatal(err)
			}
			if v.ShardCount() > 0 {
				capture = v.CapturePos(0)
			}
			for i := range v.ATTCount() {
				e, _ := v.ATT(i)
				listed = listed || e.TxID == txid
			}
		}
	}
	if err := errors.Join(lg.TailError(), lg.Close()); err != nil {
		t.Fatal(err)
	}
	if initAt == 0 || initAt >= capture || capture > beginAt || listed {
		t.Fatalf("UNDO_PAGE_INIT at %d, capture at %d, TXHDR at %d, listed %t: not the case to test", initAt, capture, beginAt, listed)
	}
}
