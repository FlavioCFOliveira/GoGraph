package cypher

// in_transactions_test.go — CALL { … } IN TRANSACTIONS (rmp #3201): per-batch
// commits, what a failure leaves committed, the refusals, and the compile-time
// placement rules. docs/design-statement-lifecycle.md Part B is the design.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// itxWALEngine returns a WAL-backed engine over a fresh directory, so every
// batch goes through the store's commit path.
func itxWALEngine(t *testing.T) *Engine {
	t.Helper()
	eng, _, w := riOpen(t, t.TempDir())
	t.Cleanup(func() { _ = w.Close() })
	return eng
}

// itxRun runs q through RunInTx and returns its rows, or the error of the call
// or of the iteration.
func itxRun(t *testing.T, eng *Engine, q string, params map[string]expr.Value) ([][]expr.Value, error) {
	t.Helper()
	r, err := eng.RunInTx(context.Background(), q, params)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	var rows [][]expr.Value
	for r.Next() {
		row := make([]expr.Value, len(r.Columns()))
		for i := range row {
			row[i] = r.ValueAt(i)
		}
		rows = append(rows, row)
	}
	return rows, r.Err()
}

// itxCount returns the integer in the single cell of a read query.
func itxCount(t *testing.T, eng *Engine, q string) int64 {
	t.Helper()
	r, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }()
	if !r.Next() {
		t.Fatalf("%s: no row (err %v)", q, r.Err())
	}
	v, ok := r.ValueAt(0).(expr.IntegerValue)
	if !ok {
		t.Fatalf("%s: cell %#v is not an integer", q, r.ValueAt(0))
	}
	return int64(v)
}

// itxInt asserts that v is the integer want.
func itxInt(t *testing.T, v expr.Value, want int64) {
	t.Helper()
	if got, ok := v.(expr.IntegerValue); !ok || int64(got) != want {
		t.Fatalf("value %#v, want %d", v, want)
	}
}

// TestInTransactions_SecondReaderSeesCommittedBatches is AC 2: a statement of 10
// rows in batches of 3 commits after every batch, and a second reader running
// while the statement is paused between batches sees exactly the batches
// committed so far.
func TestInTransactions_SecondReaderSeesCommittedBatches(t *testing.T) {
	eng := itxWALEngine(t)
	at := make(chan int64)
	resume := make(chan struct{})
	eng.inTxBatchCommittedHookForTest = func(k int64) {
		at <- k
		<-resume
	}
	type outcome struct {
		rows [][]expr.Value
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		rows, err := itxRun(t, eng,
			"UNWIND range(1, 10) AS i CALL { WITH i CREATE (:B {i: i}) } IN TRANSACTIONS OF 3 ROWS RETURN count(*) AS c", nil)
		done <- outcome{rows, err}
	}()
	for _, want := range []int64{3, 6, 9, 10} {
		k := <-at
		if got := itxCount(t, eng, "MATCH (b:B) RETURN count(b)"); got != want {
			t.Fatalf("after batch %d a second reader sees %d :B nodes, want %d", k, got, want)
		}
		resume <- struct{}{}
	}
	o := <-done
	if o.err != nil {
		t.Fatalf("statement: %v", o.err)
	}
	if len(o.rows) != 1 {
		t.Fatalf("rows = %v, want one", o.rows)
	}
	itxInt(t, o.rows[0][0], 10)
}

// TestInTransactions_LaterBatchesSeeEarlierBatches: every run of the body sees
// every node the runs before it created, in its own batch and in earlier ones.
func TestInTransactions_LaterBatchesSeeEarlierBatches(t *testing.T) {
	eng := itxWALEngine(t)
	if _, err := itxRun(t, eng,
		"UNWIND range(1, 7) AS i CALL { WITH i OPTIONAL MATCH (s:S) WITH i, count(s) AS seen CREATE (:S {i: i, seen: seen}) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := itxRun(t, eng, "MATCH (s:S) RETURN s.i, s.seen ORDER BY s.i", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 7 {
		t.Fatalf("%d :S nodes, want 7", len(rows))
	}
	for i, row := range rows {
		itxInt(t, row[0], int64(i+1))
		itxInt(t, row[1], int64(i))
	}
}

// TestInTransactions_FailureInBatchK is AC 3: a failure in batch k rolls batch k
// back, leaves batches 1..k-1 committed, and reports both.
func TestInTransactions_FailureInBatchK(t *testing.T) {
	t.Run("runtime error", func(t *testing.T) {
		eng := itxWALEngine(t)
		// Rows 7..9 form batch 3; row 7 divides by zero after the body created its node.
		_, err := itxRun(t, eng,
			"UNWIND range(1, 10) AS i CALL { WITH i CREATE (:F {i: i}) WITH i RETURN 1 / (i - 7) AS x } IN TRANSACTIONS OF 3 ROWS RETURN count(*) AS c", nil)
		var ite *InTransactionsError
		if !errors.As(err, &ite) {
			t.Fatalf("err = %v, want *InTransactionsError", err)
		}
		if ite.Batch != 3 || ite.CommittedBatches != 2 {
			t.Fatalf("Batch = %d, CommittedBatches = %d, want 3 and 2", ite.Batch, ite.CommittedBatches)
		}
		if got := itxCount(t, eng, "MATCH (f:F) RETURN count(f)"); got != 6 {
			t.Fatalf("%d :F nodes after the failure, want the 6 of batches 1 and 2", got)
		}
		if got := itxCount(t, eng, "MATCH (f:F) WHERE f.i >= 7 RETURN count(f)"); got != 0 {
			t.Fatalf("%d :F nodes of the failed batch survived", got)
		}
	})
	t.Run("unique constraint", func(t *testing.T) {
		eng := itxWALEngine(t)
		riMust(t, eng, "CREATE CONSTRAINT u_k FOR (u:U) REQUIRE u.k IS UNIQUE")
		riMust(t, eng, "CREATE (:U {k: 5})")
		// Batch 3 holds rows 5 and 6; row 5 collides with the existing node.
		_, err := itxRun(t, eng,
			"UNWIND range(1, 9) AS i CALL { WITH i CREATE (:U {k: i}) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil)
		var ite *InTransactionsError
		if !errors.As(err, &ite) || ite.Batch != 3 || ite.CommittedBatches != 2 {
			t.Fatalf("err = %v, want an InTransactionsError for batch 3 after 2 committed", err)
		}
		if got := itxCount(t, eng, "MATCH (u:U) RETURN count(u)"); got != 5 {
			t.Fatalf("%d :U nodes, want 5 (the seed and batches 1 and 2)", got)
		}
		for k, want := range map[int64]int64{4: 1, 5: 1, 6: 0, 7: 0} {
			q := "MATCH (u:U {k: " + itxItoa(k) + "}) RETURN count(u)"
			if got := itxCount(t, eng, q); got != want {
				t.Fatalf("%s = %d, want %d", q, got, want)
			}
		}
		// The rolled-back batch released its UNIQUE reservation: 6 can be created.
		riMust(t, eng, "CREATE (:U {k: 6})")
	})
}

// TestInTransactionsError_Message pins the error's text and its split into
// [InTransactionsError.Prefix] and the cause, which the Bolt server relies on to
// rewrite the cause alone (rmp #3364).
func TestInTransactionsError_Message(t *testing.T) {
	cause := errors.New("boom")
	cases := []struct {
		name       string
		err        *InTransactionsError
		wantPrefix string
	}{
		{"in a batch", &InTransactionsError{Batch: 4, CommittedBatches: 3, Err: cause},
			"cypher: CALL { … } IN TRANSACTIONS failed in batch 4, which was rolled back; 3 earlier batch(es) remain committed"},
		{"after the last batch", &InTransactionsError{Batch: 0, CommittedBatches: 2, Err: cause},
			"cypher: CALL { … } IN TRANSACTIONS failed after the last batch; 2 earlier batch(es) remain committed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.err.Prefix(); got != c.wantPrefix {
				t.Fatalf("Prefix() = %q, want %q", got, c.wantPrefix)
			}
			if got, want := c.err.Error(), c.wantPrefix+": boom"; got != want {
				t.Fatalf("Error() = %q, want %q", got, want)
			}
		})
	}
}

func itxItoa(i int64) string { return strconv.FormatInt(i, 10) }

// TestInTransactions_ReturningBodyReadsAfterTheLastBatch: the clauses after the
// CALL read at an instant after the last batch, so a node the body created and
// returned is readable there.
func TestInTransactions_ReturningBodyReadsAfterTheLastBatch(t *testing.T) {
	eng := itxWALEngine(t)
	rows, err := itxRun(t, eng,
		"UNWIND range(1, 5) AS i CALL { WITH i CREATE (n:R {i: i * 10}) RETURN n } IN TRANSACTIONS OF 2 ROWS RETURN i, n.i AS ni ORDER BY i", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("%d rows, want 5", len(rows))
	}
	for k, row := range rows {
		itxInt(t, row[0], int64(k+1))
		itxInt(t, row[1], int64(k+1)*10)
	}
}

// TestInTransactions_Forms covers the batch-size forms, a leading CALL, a
// read-only body through RunAny, and the counters summed over the batches.
func TestInTransactions_Forms(t *testing.T) {
	eng := itxWALEngine(t)
	var batches int64
	eng.inTxBatchCommittedHookForTest = func(k int64) { batches = k }

	rows, err := itxRun(t, eng,
		"UNWIND range(1, 9) AS i CALL { WITH i CREATE (:P {i: i}) } IN TRANSACTIONS OF $n ROWS RETURN count(*) AS c",
		map[string]expr.Value{"n": expr.IntegerValue(4)})
	if err != nil {
		t.Fatal(err)
	}
	itxInt(t, rows[0][0], 9)
	if batches != 3 {
		t.Fatalf("OF $n ROWS with n = 4 over 9 rows committed %d batches, want 3", batches)
	}

	r, err := eng.RunInTx(context.Background(),
		"UNWIND range(1, 5) AS i CALL { WITH i CREATE (:Q) } IN TRANSACTIONS RETURN count(*) AS c", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Counters().NodesCreated; got != 5 {
		t.Fatalf("NodesCreated = %d, want 5 summed over the batches", got)
	}
	_ = r.Close()
	if batches != 1 {
		t.Fatalf("the default batch size committed %d batches for 5 rows, want 1", batches)
	}

	rows, err = itxRun(t, eng, "CALL { CREATE (:L) } IN TRANSACTIONS OF 1 ROW RETURN 1 AS one", nil)
	if err != nil {
		t.Fatalf("leading CALL: %v", err)
	}
	if len(rows) != 1 || itxCount(t, eng, "MATCH (l:L) RETURN count(l)") != 1 {
		t.Fatalf("leading CALL: rows %v", rows)
	}

	ar, err := eng.RunAny(context.Background(),
		"UNWIND range(1, 3) AS i CALL { WITH i RETURN i * 2 AS d } IN TRANSACTIONS OF 2 ROWS RETURN sum(d) AS s", nil)
	if err != nil {
		t.Fatalf("RunAny with a read-only body: %v", err)
	}
	if !ar.Next() {
		t.Fatalf("RunAny: no row (err %v)", ar.Err())
	}
	itxInt(t, ar.ValueAt(0), 12)
	_ = ar.Close()

	// An outer query that produces no row runs no batch.
	batches = 0
	rows, err = itxRun(t, eng, "MATCH (x:Nothing) CALL { WITH x CREATE (:Never) } IN TRANSACTIONS RETURN count(*) AS c", nil)
	if err != nil {
		t.Fatal(err)
	}
	itxInt(t, rows[0][0], 0)
	if batches != 0 || itxCount(t, eng, "MATCH (n:Never) RETURN count(n)") != 0 {
		t.Fatalf("an empty outer query committed %d batches", batches)
	}

	for _, n := range []expr.Value{expr.IntegerValue(0), expr.IntegerValue(-2)} {
		if _, err := itxRun(t, eng,
			"UNWIND [1] AS i CALL { WITH i CREATE (:Z) } IN TRANSACTIONS OF $n ROWS RETURN count(*) AS c",
			map[string]expr.Value{"n": n}); err == nil {
			t.Fatalf("batch size %v accepted", n)
		}
	}
	if got := itxCount(t, eng, "MATCH (z:Z) RETURN count(z)"); got != 0 {
		t.Fatalf("a refused batch size wrote %d nodes", got)
	}
}

// TestInTransactions_RefusedOutsideAutocommit is AC 4: Run, a Session's Run, and
// both kinds of explicit transaction refuse the statement with
// ErrInTransactionsNotAutocommit and write nothing.
func TestInTransactions_RefusedOutsideAutocommit(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
	const writing = "UNWIND [1, 2] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS RETURN count(*) AS c"
	const reading = "UNWIND [1, 2] AS i CALL { WITH i RETURN i AS j } IN TRANSACTIONS RETURN count(*) AS c"
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInTransactionsNotAutocommit) {
			t.Fatalf("%s: err = %v, want ErrInTransactionsNotAutocommit", name, err)
		}
	}
	for _, q := range []string{writing, reading, "EXPLAIN " + writing} {
		_, err := eng.Run(ctx, q, nil)
		check("Run "+q, err)
		_, err = eng.NewSession().Run(ctx, q, nil)
		check("Session.Run "+q, err)

		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(q, nil)
		check("BeginTx Exec "+q, err)
		_ = tx.Rollback()

		rtx, err := eng.BeginReadTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = rtx.Exec(q, nil)
		check("BeginReadTx Exec "+q, err)
		_ = rtx.Rollback()
	}
	if got := itxCount(t, eng, "MATCH (x:X) RETURN count(x)"); got != 0 {
		t.Fatalf("a refused statement wrote %d nodes", got)
	}
	// A read-only statement that merely names a property `transactions` still runs.
	if _, err := eng.Run(ctx, "UNWIND [1] AS transactions RETURN transactions", nil); err != nil {
		t.Fatalf("an identifier named transactions: %v", err)
	}
	rtx, err := eng.BeginReadTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback() }()
	if _, err := rtx.Exec("UNWIND [1] AS transactions RETURN transactions", nil); err != nil {
		t.Fatalf("an identifier named transactions in a read transaction: %v", err)
	}
	// EXPLAIN and PROFILE of the autocommit form are refused rather than mis-planned.
	if _, err := eng.RunInTx(ctx, "PROFILE "+writing, nil); !errors.Is(err, errInTxPlanPrefix) {
		t.Fatalf("PROFILE: err = %v, want errInTxPlanPrefix", err)
	}
}

// TestInTransactions_CompileTimeRules: the placement rules and the unsupported
// options are refused before anything runs.
func TestInTransactions_CompileTimeRules(t *testing.T) {
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
	for _, c := range []struct{ q, want string }{
		{"UNWIND [1] AS i CALL { WITH i CALL { WITH i CREATE (:X) } IN TRANSACTIONS RETURN 1 AS o } RETURN o", "nested"},
		{"MATCH (n) WHERE EXISTS { CALL { CREATE (:X) } IN TRANSACTIONS MATCH (m) RETURN m } RETURN n", ""},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS RETURN i UNION UNWIND [2] AS i RETURN i", "UNION"},
		{"CREATE (:Y) WITH 1 AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS RETURN i", "only inside the subquery body"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS SET i.x = 1 RETURN i", ""},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS WITH i CALL { WITH i CREATE (:Y) } IN TRANSACTIONS RETURN i", "at most one"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 0 ROWS RETURN i", "positive integer"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF i ROWS RETURN i", "integer literal or a parameter"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 2 LINES RETURN i", "supports only the form"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN BATCHES RETURN i", "supports only the form"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS ON ERROR CONTINUE RETURN i", "supports only the form"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN 2 CONCURRENT TRANSACTIONS RETURN i", "supports only the form"},
		{"UNWIND [1] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS REPORT STATUS AS s RETURN i", "supports only the form"},
	} {
		_, err := eng.RunInTx(context.Background(), c.q, nil)
		if err == nil {
			t.Fatalf("%s: accepted", c.q)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want it to mention %q", c.q, err, c.want)
		}
	}
	if got := itxCount(t, eng, "MATCH (n) RETURN count(n)"); got != 0 {
		t.Fatalf("a refused statement wrote %d nodes", got)
	}
}

// TestInTransactions_StopsBetweenBatches: a cancelled context and a revoked
// outer snapshot each stop the statement before the next batch, with the
// earlier batches committed.
func TestInTransactions_StopsBetweenBatches(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		eng := itxWALEngine(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		eng.inTxBatchCommittedHookForTest = func(k int64) {
			if k == 1 {
				cancel()
			}
		}
		_, err := eng.RunInTx(ctx, "UNWIND range(1, 6) AS i CALL { WITH i CREATE (:C) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil)
		var ite *InTransactionsError
		if !errors.As(err, &ite) || ite.Batch != 2 || ite.CommittedBatches != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want batch 2 cancelled after 1 committed", err)
		}
		if got := itxCount(t, eng, "MATCH (c:C) RETURN count(c)"); got != 2 {
			t.Fatalf("%d :C nodes, want the 2 of batch 1", got)
		}
	})
	t.Run("revoked outer snapshot", func(t *testing.T) {
		g := lpg.New[string, float64](adjlist.Config{})
		eng := NewEngine(g)
		if err := g.AddNode("a"); err != nil {
			t.Fatal(err)
		}
		eng.inTxBatchCommittedHookForTest = func(k int64) {
			if k == 1 {
				itxChurnUntilRevoked(t, g)
			}
		}
		_, err := eng.RunInTx(context.Background(),
			"UNWIND range(1, 6) AS i CALL { WITH i CREATE (:V) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil)
		var ite *InTransactionsError
		if !errors.As(err, &ite) || ite.Batch != 2 || ite.CommittedBatches != 1 || !errors.Is(err, lpg.ErrSnapshotTooOld) {
			t.Fatalf("err = %v, want batch 2 stopped by ErrSnapshotTooOld after 1 committed", err)
		}
		g.SetMVCCRetentionBudget(0)
		if got := itxCount(t, eng, "MATCH (v:V) RETURN count(v)"); got != 2 {
			t.Fatalf("%d :V nodes, want the 2 of batch 1", got)
		}
	})
}

// itxChurnUntilRevoked shrinks the retention budget and writes until the vacuum
// revokes the oldest revocable reader — the statement's outer snapshot, the only
// reader open while the statement waits between batches.
func itxChurnUntilRevoked(t *testing.T, g *lpg.Graph[string, float64]) {
	t.Helper()
	g.SetMVCCRetentionBudget(1)
	for i := int64(0); g.MVCCStats().SnapshotsRevoked == 0; i++ {
		if i > 2_000_000 {
			t.Fatalf("no snapshot revoked: %+v", g.MVCCStats())
		}
		if err := g.SetNodeProperty("a", "w", lpg.Int64Value(i)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestInTransactions_BatchWaitsForThePreviousCommit: batch k+1 must observe
// batch k even while an unrelated, older commit holds the visible frontier
// back. A peer transaction reserves a commit instant before the statement
// starts and publishes it 100 ms after batch 1 commits, so for those 100 ms the
// frontier sits below batch 1's instant. A batch that took its start instant
// from the frontier without waiting for its own session's last commit would
// start below batch 1 and miss it; the session wait holds batch 2 until the
// frontier passes batch 1.
func TestInTransactions_BatchWaitsForThePreviousCommit(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	peer := g.BeginVersionedTx()
	if g.AllocateCommitTS(peer) == 0 {
		t.Fatal("the peer transaction reserved no commit instant")
	}
	released := make(chan struct{})
	eng.inTxBatchCommittedHookForTest = func(k int64) {
		if k == 1 {
			go func() {
				time.Sleep(100 * time.Millisecond)
				g.EndVersionedTx(peer)
				close(released)
			}()
		}
	}
	if _, err := itxRun(t, eng,
		"UNWIND range(1, 4) AS i CALL { WITH i OPTIONAL MATCH (s:W) WITH i, count(s) AS seen CREATE (:W {i: i, seen: seen}) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil); err != nil {
		t.Fatal(err)
	}
	<-released
	rows, err := itxRun(t, eng, "MATCH (s:W) RETURN s.i, s.seen ORDER BY s.i", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("%d :W nodes, want 4", len(rows))
	}
	for i, row := range rows {
		itxInt(t, row[0], int64(i+1))
		itxInt(t, row[1], int64(i))
	}
}

// TestCallSubquery_ConcludesStatement: a statement may end with a unit CALL
// subquery, plain or IN TRANSACTIONS, and returns no row and no column; one that
// returns columns must be followed by RETURN (Neo4j Query.checkLastClause).
func TestCallSubquery_ConcludesStatement(t *testing.T) {
	eng := itxWALEngine(t)
	var batches int64
	eng.inTxBatchCommittedHookForTest = func(k int64) { batches = k }
	for _, c := range []struct {
		q, label string
		want     int64
		batches  int64
	}{
		{"UNWIND range(1, 3) AS i CALL { WITH i CREATE (:E1 {i: i}) }", "E1", 3, 0},
		{"UNWIND range(1, 5) AS i CALL { WITH i CREATE (:E2 {i: i}) } IN TRANSACTIONS OF 2 ROWS", "E2", 5, 3},
		{"MATCH (n:E2) WITH n CALL { WITH n SET n.done = true } IN TRANSACTIONS OF 4 ROWS", "E2", 5, 2},
		{"CALL { CALL { CREATE (:E3) } }", "E3", 1, 0},
	} {
		batches = 0
		r, err := eng.RunInTx(context.Background(), c.q, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		if cols := r.Columns(); len(cols) != 0 {
			t.Fatalf("%s: columns %v, want none", c.q, cols)
		}
		if r.Next() {
			t.Fatalf("%s: returned a row", c.q)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		_ = r.Close()
		if got := itxCount(t, eng, "MATCH (n:"+c.label+") RETURN count(n)"); got != c.want {
			t.Fatalf("%s: %d :%s nodes, want %d", c.q, got, c.label, c.want)
		}
		if batches != c.batches {
			t.Fatalf("%s: %d batches committed, want %d", c.q, batches, c.batches)
		}
	}
	if got := itxCount(t, eng, "MATCH (n:E2) WHERE n.done RETURN count(n)"); got != 5 {
		t.Fatalf("%d :E2 nodes marked done, want 5", got)
	}
	for _, q := range []string{
		"UNWIND [1] AS i CALL { WITH i CREATE (n:E4) RETURN n }",
		"UNWIND [1] AS i CALL { WITH i CREATE (n:E4) RETURN n } IN TRANSACTIONS",
	} {
		_, err := eng.RunInTx(context.Background(), q, nil)
		if err == nil || !strings.Contains(err.Error(), "cannot conclude with a CALL subquery that returns columns") {
			t.Fatalf("%s: err = %v, want the concluding-CALL refusal", q, err)
		}
	}
	if got := itxCount(t, eng, "MATCH (n:E4) RETURN count(n)"); got != 0 {
		t.Fatalf("a refused statement wrote %d nodes", got)
	}
}
