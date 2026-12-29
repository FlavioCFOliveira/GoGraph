package cypher_test

// result_cap_write_atomicity_test.go — regression gate for task #1338: a write
// statement whose result drain trips a bounded-resource guard (MaxResultRows or
// MaxResultBytes) must be rolled back ATOMICALLY, never partially committed and
// made durable.
//
// Before the fix, Result.materialize set r.rowsErr and broke out of the drain
// loop, but commitUnderBarrier consulted only rs.Err() (the pipeline error) when
// choosing between commit and rollback. The rows pulled before the trip had
// already applied their CREATE mutations eagerly in memory, so the success path
// ran: CommitWALOnly fsynced the partial transaction and the undo log was
// dropped. The caller received ErrResultRowsExceeded for a half-applied,
// durably-committed statement — an Atomicity violation.
//
// These tests drive the PUBLIC engine on both kinds of graph the AC names:
//   - lpg.New graph (no fsync): after the cap trips, the live graph must hold
//     ZERO nodes (the statement's storage transaction was rolled back);
//   - durable store: additionally, a reopen of the store must find ZERO nodes
//     (nothing of the rolled-back statement was committed).
//
// Each test FAILS on the pre-fix code (nodes survive, and for the WAL wiring
// they recover from disk) and PASSES after commitUnderBarrier treats a non-nil
// rowsErr exactly like a drain error.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// liveNodeCount (tombstone-aware, exectx_test.go) is the "0 nodes exist"
// oracle: a rolled-back CREATE may leave its key tombstoned rather than absent.

// runCappedWrite executes a write statement expected to trip a result cap,
// asserts the sentinel surfaces via Result.Err(), and closes the result. It
// also asserts Next() serves zero rows: once a cap trips, the truncated rows
// must not be iterable.
func runCappedWrite(t *testing.T, eng *cypher.Engine, query string, wantErr error) {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("RunInTx: %v", err)
	}
	defer func() { _ = res.Close() }()
	rows := 0
	for res.Next() {
		rows++
	}
	if rows != 0 {
		t.Errorf("Next served %d rows after a cap trip, want 0", rows)
	}
	if got := res.Err(); !errors.Is(got, wantErr) {
		t.Fatalf("Result.Err() = %v, want %v", got, wantErr)
	}
}

// TestRunInTx_RowCapTrip_RollsBackAtomically_Storeless is the store-less half
// of the #1338 gate: a CREATE producing more RETURN rows than MaxResultRows
// must leave ZERO nodes in the live graph — the rows applied before the trip
// are undone by the storage transaction's rollback, not kept.
func TestRunInTx_RowCapTrip_RollsBackAtomically_Storeless(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultRows: 3})

	runCappedWrite(t, eng,
		"UNWIND range(1, 8) AS i CREATE (n:Item {idx: i}) RETURN n",
		cypher.ErrResultRowsExceeded)

	if n := liveNodeCount(t, g); n != 0 {
		t.Fatalf("live graph holds %d nodes after a cap-tripped write, want 0 (partial commit)", n)
	}
}

// TestRunInTx_ByteCapTrip_RollsBackAtomically_Storeless mirrors the row-cap
// gate for the aggregate-byte budget (MaxResultBytes): both caps share the
// rowsErr signal, so both must drive the same atomic rollback.
func TestRunInTx_ByteCapTrip_RollsBackAtomically_Storeless(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultBytes: 1})

	runCappedWrite(t, eng,
		"UNWIND range(1, 8) AS i CREATE (n:Item {name: 'padding-padding-padding'}) RETURN n",
		cypher.ErrResultBytesExceeded)

	if n := liveNodeCount(t, g); n != 0 {
		t.Fatalf("live graph holds %d nodes after a byte-cap-tripped write, want 0 (partial commit)", n)
	}
}

// TestRunInTx_RowCapTrip_RollsBackAtomically_WALBacked is the WAL-backed half
// of the #1338 gate. Beyond the live-graph assertion, it proves DURABILITY was
// never granted to the truncated statement: after the store is reopened,
// recovery must reconstruct only the follow-up node. On the pre-fix code
// CommitWALOnly fsynced the partial transaction, so recovery found the nodes.
func TestRunInTx_RowCapTrip_RollsBackAtomically_WALBacked(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	g := st.Graph()
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultRows: 3})
	t.Cleanup(func() { _ = eng.Close() })

	runCappedWrite(t, eng,
		"UNWIND range(1, 8) AS i CREATE (n:Item {idx: i}) RETURN n",
		cypher.ErrResultRowsExceeded)

	// (1) Live graph: the eager mutations were rolled back, so nothing is
	// visible.
	if n := liveNodeCount(t, g); n != 0 {
		t.Fatalf("live graph holds %d nodes after a cap-tripped write, want 0 (partial commit)", n)
	}

	// (2) The writer was released: a follow-up write on the same engine must
	// not deadlock.
	done := make(chan error, 1)
	go func() { done <- runWrite(t, eng, `CREATE (:Other {idx: 99})`) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("post-trip write: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("post-trip write deadlocked: the writer was not released")
	}

	// (3) Durability: nothing was made durable for the rolled-back statement.
	// Close the engine and reopen the store from disk.
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	st.Reopen()
	if n := lpgtest.Order(t, st.Graph()); n != 1 {
		t.Fatalf("recovered graph holds %d nodes after a cap-tripped write and one follow-up node, want 1 "+
			"(partial write made durable)", n)
	}
}
