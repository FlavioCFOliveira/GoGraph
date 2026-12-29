package cypher_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// ways4147 are the ways in which the Go API commits CREATE (:X).
var ways4147 = map[string]func(context.Context, *cypher.Engine) error{
	"RunInTx": func(ctx context.Context, e *cypher.Engine) error {
		return failed4147(e.RunInTx(ctx, "CREATE (:X)", nil))
	},
	"Session.RunAnyStreamed": func(ctx context.Context, e *cypher.Engine) error {
		return failed4147(e.NewSession().RunAnyStreamed(ctx, "CREATE (:X)", nil))
	},
	"ExplicitTx.Commit": func(ctx context.Context, e *cypher.Engine) error {
		tx, err := e.BeginTx(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("CREATE (:X)", nil); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		return tx.Commit()
	},
	"IN TRANSACTIONS": func(ctx context.Context, e *cypher.Engine) error {
		return failed4147(e.RunInTx(ctx, "CALL { CREATE (:X) } IN TRANSACTIONS", nil))
	},
}

// failed4147 is the error of a statement, which can be in its result.
func failed4147(res *cypher.Result, err error) error {
	if err != nil {
		return err
	}
	return errors.Join(res.Err(), res.Close())
}

func count4147(t *testing.T, e *cypher.Engine) int64 {
	t.Helper()
	res, err := e.Run(t.Context(), "MATCH (n:X) RETURN count(n)", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }() // read to its end
	if !res.Next() {
		t.Fatal(res.Err())
	}
	return int64(res.ValueAt(0).(expr.IntegerValue))
}

// TestErrorAfterTheCommit_4147: when something panics behind the commit, such as the metrics
// backend of the host, the error says that the writes are stored, and they are.
func TestErrorAfterTheCommit_4147(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	for name, commit := range ways4147 {
		for _, durable := range []bool{true, false} {
			var armed atomic.Bool
			hook := func(uint64, uint64) {
				if armed.CompareAndSwap(true, false) {
					panic("a metrics backend of the host")
				}
			}
			hooks := &commithold.Hooks{AfterPublish: hook}
			if durable {
				hooks = &commithold.Hooks{AfterDurable: hook}
			}
			_, eng, closeStore := openPanicStore(t, &paged.Options{CommitHooks: hooks})
			armed.Store(true)
			err := commit(t.Context(), eng)
			if armed.Load() {
				t.Errorf("%s: the hook did not run", name)
			}
			if !errors.Is(err, cypher.ErrCommitted) || !errors.Is(err, cypher.ErrInternalPanic) || errors.Is(err, cypher.ErrCommitUnknown) {
				t.Errorf("%s, before the publication %t: %v, want ErrCommitted and ErrInternalPanic", name, durable, err)
			}
			if ite, ok := errors.AsType[*cypher.InTransactionsError](err); ok != (name == "IN TRANSACTIONS") || ok && (ite.CommittedBatches != 1 || ite.Batch != 0) {
				t.Errorf("%s: %+v", name, ite)
			}
			if n := count4147(t, eng); n != 1 {
				t.Errorf("%s: %d nodes, want the one that is committed", name, n)
			}
			closeStore()
		}
	}
}

// TestCommitWithoutConfirmation_4147: when the fsync of the COMMIT record fails, the error says that
// it is not known what is stored. Both ends happen: the next process finds the record, or a power
// failure takes it away.
func TestCommitWithoutConfirmation_4147(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	for name, commit := range ways4147 {
		d := simdisk.NewDisk(env.Rand().Uint64(), 0)
		if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
			t.Fatal(err)
		}
		open := func() (*store.Opened[string, float64], *cypher.Engine) {
			o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: d.WALFS(), PageCacheBytes: 16 << 20})
			if err != nil {
				t.Fatal(err)
			}
			return o, cypher.NewEngineWithOpened(o)
		}
		o, eng := open()
		// The first node of a store syncs the log for the range of its key; the fault is for the commit.
		if err := failed4147(eng.RunInTx(t.Context(), "CREATE (:First)", nil)); err != nil {
			t.Fatal(err)
		}
		d.ArmSyncFaultForPath(dir + "/wal.d/0000000000000001.wal")
		err := commit(t.Context(), eng)
		if !errors.Is(err, cypher.ErrCommitUnknown) || !errors.Is(err, lpg.ErrStoreUnavailable) || errors.Is(err, cypher.ErrCommitted) {
			t.Errorf("%s: %v, want ErrCommitUnknown and ErrStoreUnavailable", name, err)
		}
		// The next one is refused before it begins: nothing of it can be stored.
		if _, err := eng.RunInTx(t.Context(), "CREATE (:X)", nil); !errors.Is(err, lpg.ErrStoreUnavailable) || errors.Is(err, cypher.ErrCommitUnknown) {
			t.Errorf("%s: a write to the stopped store: %v", name, err)
		}
		_ = o.Close() // the store has stopped, and says so again
		o, eng = open()
		if n := count4147(t, eng); n > 1 {
			t.Errorf("%s: %d nodes after the next open", name, n)
		}
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	}
}

// TestNothingStoredAfterOtherErrors_4147: a context that ends at any look of a write, or a refused
// statement, gives an error that matches neither, and nothing is stored.
func TestNothingStoredAfterOtherErrors_4147(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	_, eng, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	var before int64
	for name, commit := range ways4147 {
		failed := 0
		for looks := int64(0); ; looks++ {
			if looks == 5000 {
				t.Fatalf("%s: it never succeeds", name)
			}
			ctx := &endsAtLook{Context: t.Context(), done: make(chan struct{})}
			ctx.left.Store(looks)
			err := commit(ctx, eng)
			n := count4147(t, eng)
			if err == nil {
				if n != before+1 {
					t.Fatalf("%s: a success stored %d nodes", name, n-before)
				}
				before = n
				break
			}
			failed++
			if n != before {
				t.Fatalf("%s, context ends at look %d: %v, and %d nodes are stored", name, looks, err, n-before)
			}
			if errors.Is(err, cypher.ErrCommitted) || errors.Is(err, cypher.ErrCommitUnknown) {
				t.Fatalf("%s, context ends at look %d: %v, and nothing is stored", name, looks, err)
			}
		}
		if failed == 0 {
			t.Errorf("%s: no look at the context", name)
		}
	}
}

// endsAtLook is a context that ends when it was asked left times whether it has.
type endsAtLook struct {
	context.Context //nolint:containedctx // it is one
	left            atomic.Int64
	done            chan struct{}
}

func (c *endsAtLook) ended() bool {
	n := c.left.Add(-1)
	if n == -1 {
		close(c.done)
	}
	return n < 0
}

func (c *endsAtLook) Err() error {
	if c.ended() {
		return context.Canceled
	}
	return nil
}

func (c *endsAtLook) Done() <-chan struct{} {
	c.ended()
	return c.done
}
