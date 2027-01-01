package cypher

// constraint_straddle_test.go — a transaction open when CREATE CONSTRAINT
// starts is validated against the new constraint at its commit (rmp #2936).
//
// On the paged engine the constraint DDL waits until every transaction that
// began before it has ended (paged.Graph.awaitSnapshotsFrom); a transaction
// that commits meanwhile is validated against the new constraint at its
// commit. The old engine let the DDL complete while the transaction stayed
// open, so these tests ran it on the test goroutine; they now run it on its
// own goroutine (straddleDDLWaits), require it not to complete while the
// older transaction is open, and join it after that transaction ends.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// straddleOptions is the codec pair and the test fsync latency the durable
// wiring opens its store with.
func straddleOptions(t *testing.T) store.Options[string, float64] {
	return store.Options[string, float64]{
		Codec:          txn.NewStringCodec(),
		WeightCodec:    txn.NewFloat64WeightCodec(),
		SyncLatency:    synclatency.ForTest(t),
		PageCacheBytes: 4 << 20,
	}
}

// straddleEngine returns an empty engine on either wiring: in memory, or over a
// durable store opened with store.Open in a fresh directory. For the durable
// wiring it also returns the directory and the opened store, which the test
// closes before it reopens the directory; the store is otherwise closed in
// t.Cleanup.
func straddleEngine(t *testing.T, walBacked bool) (*Engine, string, *store.Opened[string, float64]) {
	t.Helper()
	if !walBacked {
		return NewEngine(lpgtest.StringFloat64(t)), "", nil
	}
	dir := t.TempDir()
	o, err := store.Open(dir, straddleOptions(t))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { // close before the directory is removed (rmp #3095)
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("store.Close: %v", err)
		}
	})
	return NewEngineWithOpened(o), dir, o
}

// straddleRun runs q autocommit and returns its verdict.
func straddleRun(eng *Engine, q string) error {
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	err = res.Err()
	_ = res.Close()
	return err
}

// straddleExec runs q inside tx.
func straddleExec(t *testing.T, tx *ExplicitTx, q string) {
	t.Helper()
	res, err := tx.ExecAny(q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	for res.Next() {
	}
	_ = res.Close()
}

// straddleNodes counts the :L nodes whose s equals v, by a scan.
func straddleNodes(t *testing.T, eng *Engine, v string) int64 {
	return commitStateCount(t, eng, fmt.Sprintf(`MATCH (n:L) WHERE n.s + '' = '%s' RETURN count(n) AS c`, v))
}

func straddleWirings(t *testing.T, fn func(t *testing.T, walBacked bool)) {
	for _, walBacked := range []bool{false, true} {
		name := "mem"
		if walBacked {
			name = "wal"
		}
		t.Run(name, func(t *testing.T) { fn(t, walBacked) })
	}
}

// straddleDDLStart starts ddl on its own goroutine and returns the channel its
// verdict arrives on. On the paged engine a constraint DDL waits for every
// transaction that began before it, so a test that holds one open on its own
// goroutine must not run the DDL there.
func straddleDDLStart(eng *Engine, ddl string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- straddleRun(eng, ddl) }()
	return done
}

// straddleDDLWaits is straddleDDLStart that also requires the DDL not to
// complete within straddleWaitProbe, because an older transaction is still
// open.
func straddleDDLWaits(tb testing.TB, eng *Engine, ddl string) <-chan error {
	tb.Helper()
	done := straddleDDLStart(eng, ddl)
	select {
	case err := <-done:
		tb.Fatalf("%s completed (%v) while an older transaction was still open", ddl, err)
	case <-time.After(straddleWaitProbe):
	}
	return done
}

// straddleWaitProbe is how long straddleDDLWaits requires the DDL to stay
// blocked; straddleDDLDeadline bounds the waits for steps of constant cost
// (awaitNotNullInForce). straddleHangMargin is how long before the test
// binary's -timeout straddleDDLVerdict reports a hang.
const (
	straddleWaitProbe   = 200 * time.Millisecond
	straddleDDLDeadline = 30 * time.Second
	straddleHangMargin  = 30 * time.Second
)

// straddleDDLVerdict returns the verdict of a DDL started by straddleDDLWaits.
//
// Once the older transactions have ended the DDL still validates or backfills
// the pre-existing data, whose cost grows with the seed and with the load on
// the host, so no fixed wall-clock bound is correct (rmp #3621). The wait ends
// on the verdict; straddleHangGuard only reports a DDL that never completes,
// with every goroutine's stack.
func straddleDDLVerdict(tb testing.TB, done <-chan error) error {
	tb.Helper()
	var guard <-chan time.Time
	if d := straddleHangGuard(tb); d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		guard = timer.C
	}
	select {
	case err := <-done:
		return err
	case <-guard:
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		tb.Fatalf("the DDL did not complete before the test binary's timeout after every older "+
			"transaction ended; goroutines:\n%s", buf)
		return nil
	}
}

// straddleHangGuard returns how long a straddle wait may last before it is
// reported as a hang: until straddleHangMargin before the test binary's
// -timeout (half the remaining time when less than twice the margin is left),
// so that the failure names the wait instead of the binary's timeout panic. It
// returns 0, meaning no guard, when the binary has no timeout (-timeout 0) or
// tb reports no deadline.
func straddleHangGuard(tb testing.TB) time.Duration {
	dt, ok := tb.(interface{ Deadline() (time.Time, bool) })
	if !ok {
		return 0
	}
	deadline, ok := dt.Deadline()
	if !ok {
		return 0
	}
	left := time.Until(deadline)
	if left < 2*straddleHangMargin {
		return max(left/2, time.Millisecond)
	}
	return left - straddleHangMargin
}

// TestConstraintStraddle_UniqueValidValueCommitsAndIsReserved: CREATE
// CONSTRAINT waits for a transaction that writes a unique value; the
// transaction commits, the constraint is then created over the value, and a
// second node with it is refused.
func TestConstraintStraddle_UniqueValidValueCommitsAndIsReserved(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		ctx := context.Background()
		eng, _, _ := straddleEngine(t, walBacked)
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, tx, `CREATE (:L {s: 'v'})`)
		ddl := straddleDDLWaits(t, eng, "CREATE CONSTRAINT us FOR (n:L) REQUIRE n.s IS UNIQUE")
		if err := tx.Commit(); err != nil {
			t.Fatalf("the transaction with a unique value was refused: %v", err)
		}
		if err := straddleDDLVerdict(t, ddl); err != nil {
			t.Fatalf("CREATE CONSTRAINT over one node with s = 'v': %v", err)
		}
		if err := straddleRun(eng, `CREATE (:L {s: 'v'})`); !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("a second node with s = 'v' returned %v, want ErrConstraintViolation", err)
		}
		if n := straddleNodes(t, eng, "v"); n != 1 {
			t.Fatalf("%d nodes with s = 'v' under a live UNIQUE constraint, want 1", n)
		}
	})
}

// TestConstraintStraddle_NotNullRefusesAtCommit: a transaction open when
// CREATE CONSTRAINT NOT NULL starts writes a node lacking the property; the DDL
// waits for it, its commit is refused against the new constraint, and it
// leaves no trace. The DDL then completes.
func TestConstraintStraddle_NotNullRefusesAtCommit(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		ctx := context.Background()
		eng, dir, o := straddleEngine(t, walBacked)
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, tx, `CREATE (:L {t: 'no-s'})`)
		ddl := straddleDDLWaits(t, eng, "CREATE CONSTRAINT nn FOR (n:L) REQUIRE n.s IS NOT NULL")
		cerr := tx.Commit()
		if !errors.Is(cerr, exec.ErrConstraintViolation) || !strings.Contains(fmt.Sprint(cerr), `"nn"`) {
			t.Errorf("Commit of a node lacking s under a NOT NULL constraint returned %v, want "+
				"ErrConstraintViolation naming the constraint", cerr)
		}
		if err := straddleDDLVerdict(t, ddl); err != nil {
			t.Fatalf("CREATE CONSTRAINT: %v", err)
		}
		if c := commitStateCount(t, eng, `MATCH (n:L) RETURN count(n) AS c`); c != 0 {
			t.Fatalf("%d :L nodes after the refused commit, want 0", c)
		}
		if walBacked {
			straddleAssertReopened(t, o, dir, `MATCH (n:L) RETURN count(n) AS c`, 0)
		}
	})
}

// straddleAssertReopened closes the store o, reopens its directory and asserts
// the count q returns there.
func straddleAssertReopened(t *testing.T, o *store.Opened[string, float64], dir, q string, want int64) {
	t.Helper()
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o2, err := store.Open(dir, straddleOptions(t))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() {
		if err := o2.Close(); err != nil {
			t.Errorf("close the reopened store: %v", err)
		}
	}()
	if c := commitStateCount(t, NewEngineWithOpened(o2), q); c != want {
		t.Fatalf("after reopening, %s = %d, want %d: the refused transaction reached the WAL", q, c, want)
	}
}

// TestConstraintStraddle_TwoStraddlersOneValue: two transactions open when
// CREATE CONSTRAINT UNIQUE starts write the same value; the DDL waits for them,
// and when they commit at once exactly one commits, the other is refused and
// leaves no trace. The DDL then completes.
func TestConstraintStraddle_TwoStraddlersOneValue(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		ctx := context.Background()
		eng, dir, o := straddleEngine(t, walBacked)
		t1, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t2, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, t1, `CREATE (:L {s: 'z', who: 1})`)
		straddleExec(t, t2, `CREATE (:L {s: 'z', who: 2})`)
		ddl := straddleDDLWaits(t, eng, "CREATE CONSTRAINT us FOR (n:L) REQUIRE n.s IS UNIQUE")
		errs := make(chan error, 2)
		start := make(chan struct{})
		for _, tx := range []*ExplicitTx{t1, t2} {
			go func(tx *ExplicitTx) { <-start; errs <- tx.Commit() }(tx)
		}
		close(start)
		var ok, refused int
		for i := 0; i < 2; i++ {
			switch err := <-errs; {
			case err == nil:
				ok++
			case errors.Is(err, exec.ErrConstraintViolation):
				refused++
			default:
				t.Fatalf("Commit: %v", err)
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("%d commits and %d refusals, want exactly one of each", ok, refused)
		}
		if err := straddleDDLVerdict(t, ddl); err != nil {
			t.Fatalf("CREATE CONSTRAINT: %v", err)
		}
		if n := straddleNodes(t, eng, "z"); n != 1 {
			t.Fatalf("%d nodes with s = 'z', want 1", n)
		}
		if seek, scan := commitStateSeekVsScan(t, eng, "z"); seek != scan {
			t.Fatalf("seek %d, scan %d: the refused transaction left an index entry", seek, scan)
		}
		if err := straddleRun(eng, `CREATE (:L {s: 'z'})`); !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("a third node with s = 'z' returned %v, want ErrConstraintViolation", err)
		}
		if err := straddleRun(eng, `CREATE (:L {s: 'y'})`); err != nil {
			t.Fatalf("a fresh value was refused: %v — the refused transaction left a reservation", err)
		}
		if walBacked {
			straddleAssertReopened(t, o, dir, `MATCH (n:L) WHERE n.s + '' = 'z' RETURN count(n) AS c`, 1)
		}
	})
}
