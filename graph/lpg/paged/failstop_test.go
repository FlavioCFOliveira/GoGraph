package paged_test

// Tests of the fail-stop contract for failures met outside a transaction
// operation (store.ErrStoreUnavailable: "every later operation returns it
// until the store is closed and reopened"):
//
//   - rmp #3742: a page write-back that fails in a checkpoint fail-stops the
//     page cache; the graph then refuses Begin, Update, View and the commit
//     of a transaction begun before the failure;
//   - rmp #3743: a poisoned WAL met by a schema statement's own store work
//     (token creation) fail-stops the store and is returned wrapping
//     store.ErrStoreUnavailable, as a transaction's durability failure is.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestPagerFailStopRefusesOperations (rmp #3742): an EIO on a data-file page
// write during a checkpoint — no transaction involved — fail-stops the page
// cache, and every later Begin, Update and View, and the commit of a
// transaction that began and wrote before the failure, is refused with
// lpg.ErrStoreUnavailable. Before the fix the graph consulted only its own
// fail-stop flag and admitted them while nothing could be written back.
func TestPagerFailStopRefusesOperations(t *testing.T) {
	testfw.Begin(t)
	dir := seedStore(t, 8)
	o, ffs := openFaulty(t, dir)
	defer func() { _ = closeOpened(t, o) }() // a fail-stopped store may report its cause at Close
	pg, ctx := o.Paged(), t.Context()
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		_, err := tx.CreateNode(ctx, []string{"Dirty"}, nil)
		return err
	}); err != nil {
		t.Fatalf("Update before the failure: %v", err)
	}
	early, err := pg.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin before the failure: %v", err)
	}
	if _, err := early.CreateNode(ctx, []string{"Early"}, nil); err != nil {
		_ = early.Rollback(ctx) // failure path: end the transaction before Close
		t.Fatalf("write before the failure: %v", err)
	}

	ffs.armWrite(true)
	cerr := pg.Components().Checkpoint.RunOnce(ctx)
	hits := ffs.faulted()
	ffs.armWrite(false)
	if hits == 0 {
		_ = early.Rollback(ctx) // failure path: end the transaction before Close
		t.Fatalf("the checkpoint wrote no page back (RunOnce: %v)", cerr)
	}
	if perr := pg.Components().Pager.Err(); !errors.Is(perr, pagecache.ErrFailed) {
		_ = early.Rollback(ctx) // failure path: end the transaction before Close
		t.Fatalf("Pager.Err() = %v after the failed write-back (RunOnce: %v), want pagecache.ErrFailed", perr, cerr)
	}

	if tx, err := pg.Begin(ctx); !errors.Is(err, lpg.ErrStoreUnavailable) {
		if tx != nil {
			_ = tx.Rollback(ctx) // admitted by mistake: end it before Close
		}
		t.Errorf("Begin after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
	if err := pg.Update(ctx, func(*paged.Tx[int, int64]) error { return nil }); !errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Errorf("Update after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
	if v, err := pg.View(ctx); !errors.Is(err, lpg.ErrStoreUnavailable) {
		if v != nil {
			v.Close()
		}
		t.Errorf("View after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
	// Last: a commit that touches the stopped page cache fail-stops the graph
	// itself, which would hide the admission checks above.
	if err := early.Commit(ctx); !errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Errorf("Commit of a transaction begun before the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
}

// TestSchemaStatementWALFailureFailStops (rmp #3743): CreateIndex and
// CreateConstraint on a store whose WAL writer an fsync EIO has poisoned —
// the statement's first store work, the creation of its new tokens, meets
// the poisoned writer outside any transaction — return an error wrapping
// store.ErrStoreUnavailable and wal.ErrDurabilityFailed, and the store
// refuses the next write the same way. Before the fix they returned the bare
// wal.ErrDurabilityFailed and the store kept admitting transactions.
func TestSchemaStatementWALFailureFailStops(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		ddl  func(context.Context, *paged.Graph[int, float64]) error
	}{
		{"CreateIndex", func(ctx context.Context, pg *paged.Graph[int, float64]) error {
			_, err := pg.CreateIndex(ctx, paged.IndexSpec{Name: "i_fresh", Token: "Fresh", PropKey: "fresh", Entity: record.SchemaNodes, Kind: 2})
			return err
		}},
		{"CreateConstraint", func(ctx context.Context, pg *paged.Graph[int, float64]) error {
			_, err := pg.CreateConstraint(ctx, paged.ConstraintSpec{Name: "c_fresh", Token: "Fresh", PropKey: "fresh", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			root := filepath.Join(env.TempDir(), "sim")
			simRoot(t, d, root)
			dir := filepath.Join(root, "store")
			segDir := wal.SegmentDir(filepath.Join(dir, paged.WALFileName)) + string(filepath.Separator)
			var armed atomic.Bool
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			c.FailOn(func(op faultfs.Op) error {
				if armed.Load() && op.Kind == faultfs.KindSync && strings.HasPrefix(op.Path, segDir) {
					return syscall.EIO
				}
				return nil
			})
			o := openSpill(t, dir, c.PageFS(d.PageFS()), c.WALFS(d.WALFS()))
			pg, ctx := o.Paged(), t.Context()

			// Poison the WAL writer with no transaction involved: an un-forced
			// token record, then an fsync that fails.
			armed.Store(true)
			if _, err := pg.Tokens().Create(ctx, record.TokenLabel, "Poison"); err != nil {
				t.Fatalf("create the token to sync: %v", err)
			}
			serr := pg.Components().WAL.Sync()
			armed.Store(false)
			if perr := pg.Components().WAL.Poisoned(); !errors.Is(perr, wal.ErrDurabilityFailed) {
				t.Fatalf("WAL writer not poisoned: Poisoned() = %v, Sync() = %v", perr, serr)
			}

			err := tc.ddl(ctx, pg)
			if !errors.Is(err, store.ErrStoreUnavailable) || !errors.Is(err, wal.ErrDurabilityFailed) {
				t.Fatalf("%s on a poisoned WAL: %v, want store.ErrStoreUnavailable wrapping wal.ErrDurabilityFailed", tc.name, err)
			}
			if err := pg.Update(ctx, func(*paged.Tx[int, float64]) error { return nil }); !errors.Is(err, store.ErrStoreUnavailable) {
				t.Fatalf("Update after the fail-stop: %v, want store.ErrStoreUnavailable", err)
			}
		})
	}
}
