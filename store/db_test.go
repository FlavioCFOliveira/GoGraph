package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// bareWALStack opens a WAL and a typed store over it, the pieces a DB built
// with store.New owns.
func bareWALStack(t *testing.T) (*wal.Writer, *txn.Store[string, int64]) {
	t.Helper()
	wlog, err := wal.Open(filepath.Join(t.TempDir(), "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { // close before the directory is removed (rmp #3095)
		if err := wlog.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("wal.Close: %v", err)
		}
	})
	g := lpg.New[string, int64](adjlist.Config{})
	return wlog, txn.NewStoreWithCodec(g, wlog, txn.NewStringCodec())
}

// commitEdges commits one transaction per (src,dst,label) triple through the
// store, exercising the WAL append + fsync + in-memory apply path.
func commitEdges(t *testing.T, st *txn.Store[string, int64], edges [][3]string) {
	t.Helper()
	for _, e := range edges {
		tx := st.Begin()
		if err := tx.AddEdge(e[0], e[1], 0); err != nil {
			_ = tx.Rollback()
			t.Fatalf("AddEdge %s->%s: %v", e[0], e[1], err)
		}
		if err := tx.SetEdgeLabel(e[0], e[1], e[2]); err != nil {
			_ = tx.Rollback()
			t.Fatalf("SetEdgeLabel %s->%s: %v", e[0], e[1], err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit %s->%s: %v", e[0], e[1], err)
		}
	}
}

var sampleEdges = [][3]string{
	{"alice", "bob", "KNOWS"},
	{"bob", "carol", "KNOWS"},
	{"carol", "dave", "FOLLOWS"},
}

// TestDBClose_Idempotent_Concurrent verifies that Close runs the teardown once
// and is safe under concurrent and repeated calls: every caller observes the
// same (nil) error and no double WAL close leaks an ErrWriterClosed to the
// caller.
func TestDBClose_Idempotent_Concurrent(t *testing.T) {
	t.Parallel()
	wlog, st := bareWALStack(t)
	commitEdges(t, st, sampleEdges)

	db := store.New(wlog, store.WithQuiesce(st.RunUnderCommitLock))

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	wg.Add(callers)
	for i := range callers {
		go func(i int) {
			defer wg.Done()
			// Mix the io.Closer Close() and the ctx-aware CloseCtx so both
			// methods are proven to funnel through the same sync.Once: only one
			// teardown runs no matter which entry point or how many racers.
			if i%2 == 0 {
				errs[i] = db.Close()
			} else {
				errs[i] = db.CloseCtx(context.Background())
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Close caller %d = %v; want nil (idempotent, no double-close error)", i, err)
		}
	}
	// A further serial call still returns the same cached result.
	if err := db.CloseCtx(context.Background()); err != nil {
		t.Fatalf("repeat Close = %v; want nil", err)
	}
	if err := wlog.Append([]byte("x")); !isWriterClosed(err) {
		t.Fatalf("append after Close = %v; want wal.ErrWriterClosed", err)
	}
}

// TestDBClose_BareWAL covers the DB over a bare WAL: Close closes the WAL.
func TestDBClose_BareWAL(t *testing.T) {
	t.Parallel()
	wlog, _ := bareWALStack(t)
	db := store.New(wlog)
	if err := db.CloseCtx(context.Background()); err != nil {
		t.Fatalf("db.Close (bare WAL): %v", err)
	}
	if err := wlog.Append([]byte("x")); !isWriterClosed(err) {
		t.Fatalf("append after bare-WAL Close = %v; want wal.ErrWriterClosed", err)
	}
}

// isWriterClosed reports whether err is wal.ErrWriterClosed.
func isWriterClosed(err error) bool {
	return errors.Is(err, wal.ErrWriterClosed)
}
