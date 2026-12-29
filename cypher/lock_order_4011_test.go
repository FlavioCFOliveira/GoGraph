package cypher

// lock_order_4011_test.go — rmp #4011: a writing statement takes its
// write-admission slot before the schema gate, and never waits for a slot while
// it holds the gate.
//
// The cycle on the old order: explicit transactions held every slot; another
// writer held the gate weakly and waited for a slot; DROP INDEX waited for the
// gate strongly, which stops every new weak hold; the next statement of an
// explicit transaction waited behind it, so no slot was ever returned.

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// lockOrderBackstop only keeps a regression from hanging the package.
const lockOrderBackstop = 10 * time.Second

// lockOrderEngine returns an engine over a new store with the given number of
// undo streams, which is its number of write-admission slots, and an index ix on
// (:N {v}).
func lockOrderEngine(t *testing.T, streams int) *Engine {
	t.Helper()
	e, _ := lockOrderStore(t, streams)
	return e
}

// lockOrderStore is lockOrderEngine that returns the store too.
func lockOrderStore(t *testing.T, streams int) (*Engine, *store.Opened[string, float64]) {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), filepath.Join(t.TempDir(), "store"),
		store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{Streams: streams, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("close: %v", err)
		}
		lpgtest.ForgetCleanups(t)
	})
	e := NewEngineWithOpened(o)
	lockOrderRun(t, e, "CREATE INDEX ix FOR (n:N) ON (n.v)")
	return e, o
}

func lockOrderRun(t *testing.T, e *Engine, q string) {
	t.Helper()
	if err := writeGateExec(context.Background(), e, lockOrderEntry, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func lockOrderEntry(ctx context.Context, e *Engine, q string) (*Result, error) {
	return e.RunInTx(ctx, q, nil)
}

// lockOrderExec runs one statement of an explicit transaction.
func lockOrderExec(tx *ExplicitTx, q string) error {
	res, err := tx.Exec(q, nil)
	if err != nil {
		return err
	}
	return errors.Join(res.Err(), res.Close())
}

// goroutinesIn returns the number of goroutines whose stack holds a call of the
// function named fn.
func goroutinesIn(fn string) int {
	b := make([]byte, 1<<20)
	return strings.Count(string(b[:runtime.Stack(b, true)]), fn+"(")
}

func TestWriteAdmissionPrecedesSchemaGate(t *testing.T) {
	const streams = 2
	for _, waiter := range []struct {
		name string
		run  func(ctx context.Context, e *Engine) error
	}{
		{"autocommit", func(ctx context.Context, e *Engine) error {
			return writeGateExec(ctx, e, lockOrderEntry, "CREATE (:N {v: 1})")
		}},
		{"first write of an explicit transaction", func(ctx context.Context, e *Engine) error {
			tx, err := e.BeginTx(ctx)
			if err != nil {
				return err
			}
			if err := lockOrderExec(tx, "CREATE (:N {v: 1})"); err != nil {
				return errors.Join(err, tx.Rollback())
			}
			return tx.Commit()
		}},
		{"batched statement", func(ctx context.Context, e *Engine) error {
			return writeGateExec(ctx, e, lockOrderEntry, "UNWIND [1] AS i CALL { WITH i CREATE (:N {v: i}) } IN TRANSACTIONS OF 1 ROW")
		}},
	} {
		t.Run(waiter.name, func(t *testing.T) {
			testfw.Begin(t)
			e := lockOrderEngine(t, streams)
			ctx, cancel := context.WithCancel(context.Background())
			txs := make([]*ExplicitTx, streams)
			defer func() {
				cancel()
				for _, tx := range txs {
					if tx != nil {
						_ = tx.Rollback() // after a failure; an ended transaction refuses it
					}
				}
			}()
			for i := range txs {
				var err error
				if txs[i], err = e.BeginTx(ctx); err != nil {
					t.Fatal(err)
				}
				if err := lockOrderExec(txs[i], "CREATE (:H)"); err != nil {
					t.Fatal(err)
				}
			}
			wrote, dropped, next := make(chan error, 1), make(chan error, 1), make(chan error, 1)
			go func() { wrote <- waiter.run(ctx, e) }()
			for end := time.Now().Add(lockOrderBackstop); goroutinesIn("(*admission).acquire") == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the writer does not wait for a slot: the test proves nothing")
				}
			}
			go func() { dropped <- writeGateExec(ctx, e, lockOrderEntry, "DROP INDEX ix") }()
			// The DROP waits for the gate behind the writer (the old order), or has
			// passed it and waits for a slot of its own.
			for end := time.Now().Add(lockOrderBackstop); goroutinesIn("(*Gate).StrongLockCtx") == 0 && goroutinesIn("(*admission).acquire") < 2; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("DROP INDEX waits neither for the gate nor for a slot")
				}
			}
			go func() { next <- lockOrderExec(txs[0], "CREATE (:H)") }()
			var err error
			select {
			case err = <-next:
			case <-time.After(lockOrderBackstop):
				cancel() // breaks the cycle
				t.Errorf("the explicit transaction, DROP INDEX and the waiting writer wait for each other")
				err = <-next
			}
			for i, tx := range txs {
				if err == nil {
					err = tx.Commit()
				} else if rerr := tx.Rollback(); rerr != nil {
					t.Errorf("rollback %d: %v", i, rerr)
				}
			}
			if err := errors.Join(err, <-wrote, <-dropped); err != nil {
				t.Errorf("a party failed: %v", err)
			}
			if t.Failed() {
				return
			}
			res, err := e.Run(context.Background(), "MATCH (n) RETURN count(n)", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			if !res.Next() || res.ValueAt(0).String() != "4" {
				t.Errorf("nodes = %v, want 4 (err %v)", res.ValueAt(0), res.Err())
			}
			if _, err := e.idxMgr.GetIndex("ix"); err == nil {
				t.Error("the index is still in the catalogue after DROP INDEX")
			}
		})
	}
}

// TestSchemaChangeBetweenBatches runs a DROP between two batches of one batched
// statement: the DROP does not wait for the statement, the outer query goes on
// over the index that was dropped, and the later batches run without the
// constraint that was dropped.
func TestSchemaChangeBetweenBatches(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, setup, ddl string }{
		{"DROP INDEX", "", "DROP INDEX ix"},
		{"DROP CONSTRAINT", "CREATE CONSTRAINT u FOR (c:W) REQUIRE c.k IS UNIQUE", "DROP CONSTRAINT u"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := lockOrderEngine(t, 4)
			if c.setup != "" {
				lockOrderRun(t, e, c.setup)
			}
			lockOrderRun(t, e, "UNWIND range(1, 5) AS i CREATE (:N {v: i})")
			var ddlErr error
			e.inTxBatchCommittedHookForTest = func(k int64) {
				if k != 1 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), lockOrderBackstop)
				defer cancel()
				ddlErr = writeGateExec(ctx, e, lockOrderEntry, c.ddl)
			}
			err := writeGateExec(context.Background(), e, lockOrderEntry,
				"MATCH (n:N) WHERE n.v >= 1 WITH n.v AS v CALL { WITH v CREATE (:W {k: 7}) } IN TRANSACTIONS OF 1 ROW")
			if ddlErr != nil {
				t.Errorf("%s between two batches: %v", c.ddl, ddlErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if n := writeGateCount(t, e); n != 5 {
				t.Errorf("the batches created %d nodes, want 5", n)
			}
		})
	}
}
