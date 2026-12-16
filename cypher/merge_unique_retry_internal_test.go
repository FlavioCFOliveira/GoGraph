package cypher

// merge_unique_retry_internal_test.go — the boundaries of the rmp #2987 retry,
// asserted through the race marker and the retry seam rather than by timing.
//
// Layer: short. Race-clean.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// mergeRetryEngine returns an in-memory engine with a UNIQUE constraint on
// (K).k and a retry seam counting every re-run.
func mergeRetryEngine(t *testing.T, retries *atomic.Int64) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() { _ = e.Close() })
	e.mergeRaceRetryHookForTest = func(int) { retries.Add(1) }
	if err := mergeRetryRun(context.Background(), e, "CREATE CONSTRAINT k_u FOR (n:K) REQUIRE n.k IS UNIQUE"); err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}
	return e
}

func mergeRetryRun(ctx context.Context, e *Engine, q string) error {
	res, err := e.RunInTx(ctx, q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		return err
	}
	return res.Close()
}

func mergeRetryCount(t *testing.T, e *Engine) int64 {
	t.Helper()
	res, err := e.Run(context.Background(), "MATCH (n:K {k: 0}) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("count returned no row: %v", res.Err())
	}
	c, err := strconv.ParseInt(fmt.Sprint(res.Record()["c"]), 10, 64)
	if err != nil {
		t.Fatalf("count = %#v: %v", res.Record()["c"], err)
	}
	return c
}

// TestMergeUniqueRace_VisibleHolderIsNotRetried: a holder the statement can see
// makes a deterministic violation. It must be unmarked and never re-run — a
// marker here would buy up to mergeRaceMaxAttempts executions of a statement
// that cannot succeed.
func TestMergeUniqueRace_VisibleHolderIsNotRetried(t *testing.T) {
	t.Parallel()
	var retries atomic.Int64
	e := mergeRetryEngine(t, &retries)
	ctx := context.Background()
	if err := mergeRetryRun(ctx, e, "CREATE (:K {k: 0, x: 1})"); err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	for _, q := range []string{
		"MERGE (n:K {k: 0, x: 2})",            // node MERGE: pattern differs in x
		"MERGE (n:K {k: 0, x: 2})-[:R]->(:B)", // path MERGE: same node position
	} {
		err := mergeRetryRun(ctx, e, q)
		if !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("%s: err = %v, want a constraint violation", q, err)
		}
		if isMergeUniqueRace(err) {
			t.Errorf("%s: a violation against a VISIBLE holder was marked as a race: %v", q, err)
		}
	}
	if n := retries.Load(); n != 0 {
		t.Errorf("deterministic violations were re-run %d times, want 0", n)
	}
}

// mergeRaceLoseToExplicit runs q as an autocommit statement while an explicit
// transaction holds k=0 uncommitted, and requires the paged engine's answer:
// a retriable serialization conflict, at once. A writer blocked by an explicit
// transaction in flight is never parked, because that transaction may stay
// open across client round-trips (mvcc.CommitStatus.MayWait); the rmp #2987
// re-run is for a holder that has COMMITTED after the loser's snapshot, which
// raises the marked UNIQUE violation instead. Converging is then the client's
// retry once the holder has ended (rmp #3532, lane E).
func mergeRaceLoseToExplicit(t *testing.T, e *Engine, q string) {
	t.Helper()
	if err := mergeRetryRun(context.Background(), e, q); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("%s against an explicit in-flight holder: err = %v, want a serialization conflict", q, err)
	}
}

// TestMergeUniqueRace_AutocommitConvergesOnInFlightHolder: an explicit
// transaction holds k=0 uncommitted; an autocommit MERGE of k=0 is refused
// retriably; once the holder commits, the retried MERGE matches the holder's
// node and creates nothing.
func TestMergeUniqueRace_AutocommitConvergesOnInFlightHolder(t *testing.T) {
	t.Parallel()
	var retries atomic.Int64
	e := mergeRetryEngine(t, &retries)
	ctx := context.Background()

	holder, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	t.Cleanup(func() { _ = holder.Rollback() }) // a failed assertion must not leave the store waiting on it at Close
	if _, err := drainExecForRetry(holder.Exec("MERGE (n:K {k: 0}) ON CREATE SET n.who = 'holder'", nil)); err != nil {
		t.Fatalf("holder MERGE: %v", err)
	}
	const q = "MERGE (n:K {k: 0}) ON CREATE SET n.who = 'loser'"
	mergeRaceLoseToExplicit(t, e, q)
	if err := holder.Commit(); err != nil {
		t.Fatalf("holder commit: %v", err)
	}
	if err := mergeRetryRun(ctx, e, q); err != nil {
		t.Fatalf("retried autocommit MERGE after the holder committed: %v", err)
	}
	if c := mergeRetryCount(t, e); c != 1 {
		t.Fatalf("count(K {k:0}) = %d, want 1", c)
	}
	res, err := e.Run(ctx, "MATCH (n:K {k: 0}) RETURN n.who AS who", nil)
	if err != nil {
		t.Fatalf("MATCH: %v", err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() || strings.Trim(fmt.Sprint(res.Record()["who"]), `"`) != "holder" {
		t.Fatalf("the surviving node's ON CREATE marker = %v, want the holder's alone", res.Record())
	}
}

// TestMergeUniqueRace_AutocommitCreatesAfterHolderAborts is the other outcome of
// the holder: it rolls back, so the value is free and the retried MERGE
// CREATES.
func TestMergeUniqueRace_AutocommitCreatesAfterHolderAborts(t *testing.T) {
	t.Parallel()
	var retries atomic.Int64
	e := mergeRetryEngine(t, &retries)
	ctx := context.Background()

	holder, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := drainExecForRetry(holder.Exec("MERGE (n:K {k: 0})", nil)); err != nil {
		t.Fatalf("holder MERGE: %v", err)
	}
	const q = "MERGE (n:K {k: 0}) ON CREATE SET n.who = 'loser'"
	mergeRaceLoseToExplicit(t, e, q)
	if err := holder.Rollback(); err != nil {
		t.Fatalf("holder rollback: %v", err)
	}
	if err := mergeRetryRun(ctx, e, q); err != nil {
		t.Fatalf("retried autocommit MERGE after the holder aborted: %v", err)
	}
	if c := mergeRetryCount(t, e); c != 1 {
		t.Fatalf("count(K {k:0}) = %d, want 1", c)
	}
	res, err := e.Run(ctx, "MATCH (n:K {k: 0}) RETURN n.who AS who", nil)
	if err != nil {
		t.Fatalf("MATCH: %v", err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() || strings.Trim(fmt.Sprint(res.Record()["who"]), `"`) != "loser" {
		t.Fatalf("the surviving node's ON CREATE marker = %v, want the loser's", res.Record())
	}
}

// TestMergeUniqueRace_ExplicitTxLoserUnchanged pins the behaviour the retry
// deliberately leaves alone: a statement of an EXPLICIT transaction that loses the
// race fails and is never re-run — its snapshot is the transaction's, so a re-run
// inside it could not see the winner. On the paged engine an in-flight holder
// dooms the loser with a retriable serialization conflict (first updater wins on
// the UNIQUE entry); a constraint violation is reserved for a committed holder.
func TestMergeUniqueRace_ExplicitTxLoserUnchanged(t *testing.T) {
	t.Parallel()
	var retries atomic.Int64
	e := mergeRetryEngine(t, &retries)
	ctx := context.Background()

	holder, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Rollback() }) // a failed assertion must not leave the store waiting on it at Close
	if _, err := drainExecForRetry(holder.Exec("MERGE (n:K {k: 0})", nil)); err != nil {
		t.Fatalf("holder MERGE: %v", err)
	}
	loser, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx loser: %v", err)
	}
	_, err = drainExecForRetry(loser.Exec("MERGE (n:K {k: 0})", nil))
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("explicit-tx loser: err = %v, want a serialization conflict", err)
	}
	_ = loser.Rollback() // the loser's statement already failed; its outcome is the assertion above
	if err := holder.Commit(); err != nil {
		t.Fatalf("holder commit: %v", err)
	}
	if n := retries.Load(); n != 0 {
		t.Errorf("an explicit-transaction statement was re-run %d times, want 0", n)
	}
	if c := mergeRetryCount(t, e); c != 1 {
		t.Fatalf("count(K {k:0}) = %d, want 1", c)
	}
}

// drainExecForRetry drains an ExplicitTx.Exec result and reports its error.
func drainExecForRetry(res *Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		return n, err
	}
	return n, res.Close()
}
