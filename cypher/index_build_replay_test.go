package cypher

// index_build_replay_test.go — statement helpers shared by the index-build
// tests (execStatement, drainTx).
//
// The rmp #2793 replay tests were deleted with the in-memory engine (D642): the
// white-box ones drove its build in parts (beginIndexBuild, the backfills,
// index.Manager.FinishBuild), and the statement-level one held an explicit
// transaction open across CREATE INDEX, which the paged build waits out
// (paged.Graph.awaitSnapshotsFrom) while the test waited for the build —
// measured: a deadlock past a 150 s timeout.

import (
	"context"
	"testing"
)

// execStatement runs one autocommit statement to completion.
func execStatement(tb testing.TB, e *Engine, stmt string) {
	tb.Helper()
	res, err := e.RunAny(context.Background(), stmt, nil)
	if err != nil {
		tb.Fatalf("Run %q: %v", stmt, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("drain %q: %v", stmt, err)
	}
	_ = res.Close()
}

// drainTx runs one statement on an explicit transaction to completion.
func drainTx(tb testing.TB, tx *ExplicitTx, stmt string) {
	tb.Helper()
	res, err := tx.ExecAny(stmt, nil)
	if err != nil {
		tb.Fatalf("Exec %q: %v", stmt, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("drain %q: %v", stmt, err)
	}
	_ = res.Close()
}
