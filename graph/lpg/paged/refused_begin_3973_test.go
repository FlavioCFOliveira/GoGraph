package paged_test

// Regression tests of rmp #3973: a transaction whose first write fails before its undo
// header exists kept its entry in the commit-status ring of its undo stream for good.
// Purge frees an entry through the header. When the stream came round to the entry,
// it could start no transaction any more. Each test makes the first write fail on one
// path, then sends more transactions through the stream than its ring has entries.

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type graph3973 = paged.Graph[int, int64]

// open3973 opens an in-memory store with one undo stream.
func open3973(t *testing.T, change func(*paged.Options)) *graph3973 {
	t.Helper()
	opts := smallPaged()
	opts.Streams = 1
	if change != nil {
		change(opts)
	}
	g, err := paged.OpenInMemory(t.Context(), intConfig(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeBounded(g); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

func create3973(ctx context.Context, g *graph3973) error {
	return g.Update(ctx, func(tx *paged.Tx[int, int64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
}

// begun3973 returns the number of transactions that got an undo header.
func begun3973(g *graph3973) uint64 { return g.Components().Undo.Stats().Transactions }

// turnRing3973 commits one transaction more than the ring of the only stream has
// entries.
func turnRing3973(t *testing.T, g *graph3973) {
	t.Helper()
	for n := range mvcc.CommitRingSlots + 1 {
		if err := create3973(t.Context(), g); err != nil {
			t.Fatalf("commit %d after the refused write: %v; %+v", n, err, g.Components().Status.Stats())
		}
	}
}

// TestRefusedByUndoSpaceFreesItsEntry refuses first writes at the undo space limit,
// which history held by a reader fills.
func TestRefusedByUndoSpaceFreesItsEntry(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3973(t, func(o *paged.Options) {
		o.UndoSpaceLimit, o.MaxTxUndoBytes = 2*pagefile.PageSize, 2*pagefile.PageSize
	})
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
		id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "s", Value: value.StringValue(strings.Repeat("v", 900))}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hold := g.BeginRead()
	refused := 0
	for n := 0; refused < 3; n++ {
		if n == 1000 {
			t.Fatal("the undo space never filled")
		}
		before := begun3973(g)
		err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			return tx.SetNodeProperty(ctx, id, "n", value.Int64Value(int64(n)))
		})
		if err != nil && !errors.Is(err, undo.ErrUndoSpace) {
			t.Fatal(err)
		}
		if err != nil && begun3973(g) == before {
			refused++
		}
	}
	g.EndRead(hold)
	c := g.Components()
	for deadline := time.Now().Add(30 * time.Second); c.Purger.Stats().History > 0; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if time.Now().After(deadline) {
			t.Fatalf("purge did not finish: %+v", c.Purger.Stats())
		}
	}
	turnRing3973(t, g)
}

// TestCancelledFirstWriteFreesItsEntry ends the context of a first write at each of its
// cancellation points in turn, each on a new store, whose stream has no page yet.
func TestCancelledFirstWriteFreesItsEntry(t *testing.T) {
	testfw.Begin(t)
	points, first := 0, -1
	cancelled := func(g *graph3973, n int) (minted bool, err error) {
		begun, seq := begun3973(g), g.Components().Status.HighWater(nil)[0]
		tx, err := g.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.CreateNode(expireAfter(t.Context(), n), nil, nil)
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		return g.Components().Status.HighWater(nil)[0] != seq && begun3973(g) == begun, err
	}
	for n := 0; ; n++ {
		g := open3973(t, nil)
		minted, err := cancelled(g, n)
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stop %d: %v", n, err)
		}
		if minted {
			points++
			if first < 0 {
				first = n
			}
			turnRing3973(t, g)
		}
	}
	if points == 0 {
		t.Fatal("no cancellation fell between the start of the transaction and its undo header")
	}
	t.Logf("%d cancellation points before the undo header", points)
	// More refusals in a row than the ring has entries, and then transactions.
	g := open3973(t, nil)
	for n := range 2 * mvcc.CommitRingSlots {
		if minted, err := cancelled(g, first); !minted || !errors.Is(err, context.Canceled) {
			t.Fatalf("refusal %d: %v, transaction started: %v", n, err, minted)
		}
	}
	turnRing3973(t, g)
}

// TestDiskFullAtFirstWriteFreesItsEntry refuses the first undo page of the stream.
func TestDiskFullAtFirstWriteFreesItsEntry(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	ffs := &faultFS{FS: pagefile.NewOSFS(nil)}
	opts := smallPaged()
	opts.FS, opts.Streams = ffs, 1
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"), intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeOpened(t, o); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	g := o.Paged()
	before := begun3973(g)
	ffs.arm(false, false, true)
	err = create3973(ctx, g)
	hits := ffs.faulted()
	ffs.arm(false, false, false)
	if !errors.Is(err, pagefile.ErrDiskFull) || hits == 0 || begun3973(g) != before {
		t.Fatalf("first write on a full disk: %v after %d refused extensions, %d undo headers", err, hits, begun3973(g)-before)
	}
	turnRing3973(t, g)
}

// TestPanicAtFirstWriteFreesItsEntry raises a panic in the metrics backend while the
// first undo page is linked. Not parallel: the backend is that of the process.
func TestPanicAtFirstWriteFreesItsEntry(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	p := &panicOnce{}
	installPanicBackend(t, panicBackend{p: p, frame: ").ReserveHolding(", names: []string{"undo.pages.allocated"}})
	g := open3973(t, nil)
	before := begun3973(g)
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.armed.Store(true)
	r := writeRecovering(func() error { _, err := tx.CreateNode(ctx, nil, nil); return err })
	p.armed.Store(false)
	if r != commitPanicValue || begun3973(g) != before {
		t.Fatalf("the write raised %v, with %d undo headers", r, begun3973(g)-before)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	turnRing3973(t, g)
}

// TestRefusedFirstWritesBesideCommits runs refused and committed transactions of
// several goroutines through two streams. Every commit succeeds, and its node is the
// only one of its transaction that a reader sees.
func TestRefusedFirstWritesBesideCommits(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g := open3973(t, func(o *paged.Options) { o.Streams = 2 })
	const workers, rounds = 4, 400
	var committed, refused atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		r := env.Fork()
		wg.Go(func() {
			for range rounds {
				stop := -1 // the commit is not cancelled
				if r.IntN(2) == 0 {
					stop = r.IntN(12)
				}
				wctx := ctx
				if stop >= 0 {
					wctx = expireAfter(ctx, stop)
				}
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				_, err = tx.CreateNode(wctx, []string{"N"}, nil)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("stop %d: %v", stop, err)
						_ = tx.Rollback(ctx) // the test has failed
						return
					}
					refused.Add(1)
					err = tx.Rollback(ctx)
				} else {
					committed.Add(1)
					err = tx.Commit(ctx)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if refused.Load() == 0 || committed.Load() == 0 {
		t.Fatalf("%d refused, %d committed: the test proves nothing", refused.Load(), committed.Load())
	}
	// Two writers at a time, for more turns than a ring has entries: both streams work.
	for n := range mvcc.CommitRingSlots + 1 {
		var pair [2]*paged.Tx[int, int64]
		for i := range pair {
			var err error
			if pair[i], err = g.Begin(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := pair[i].CreateNode(ctx, nil, nil); err != nil {
				t.Fatalf("turn %d, writer %d: %v; %+v", n, i, err, g.Components().Status.Stats())
			}
		}
		for _, tx := range pair {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			committed.Add(1)
		}
	}
	if n, err := g.Order(ctx); err != nil || n != uint64(committed.Load()) {
		t.Errorf("a reader sees %d nodes, %v; %d transactions committed", n, err, committed.Load())
	}
}
