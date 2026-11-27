package server

// snapshot_too_old_3156_test.go — the MVCC retention budget's revocation
// ([mvcc.ErrSnapshotTooOld], rmp #3141) reaches a Bolt client as a transient,
// retriable code (rmp #3156).
//
// Before the fix the error fell through to Neo.DatabaseError.General.UnknownError,
// which the driver never retries, although a fresh snapshot is exactly what makes
// the transaction succeed.

import (
	"fmt"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/db"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// snapshotTooOldCode is spelled out rather than read from FailureCode, so a
// change to the mapping has to change this line too. See the rationale and the
// cited source at the mapping in errors.go.
const snapshotTooOldCode = "Neo.TransientError.Transaction.Outdated"

// TestFailureCode_SnapshotTooOld pins the mapping through every shape the error
// takes on its way from the engine to the Bolt layer.
func TestFailureCode_SnapshotTooOld(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"the mvcc sentinel", mvcc.ErrSnapshotTooOld},
		{"the lpg alias", lpg.ErrSnapshotTooOld},
		// cypher/exectx.go returns a revoked read as &ErrStatementPipeline{Err: ...}.
		{"in a statement pipeline error", &cypher.ErrStatementPipeline{Err: lpg.ErrSnapshotTooOld}},
		{"wrapped once", fmt.Errorf("cypher: commit: %w", mvcc.ErrSnapshotTooOld)},
		// The shape wrapUndoFailure gives a revoked COMMIT whose undo also failed.
		{"with an undo failure", fmt.Errorf("%w (additionally: %w)", lpg.ErrSnapshotTooOld, cypher.ErrUndoFailed)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FailureCode(tc.err); got != snapshotTooOldCode {
				t.Fatalf("FailureCode = %q, want %q", got, snapshotTooOldCode)
			}
		})
	}
}

// TestFailureCode_SnapshotTooOldIsRetriedByTheRealDriver asks the official
// driver's own classifier, the one managed transactions consult, rather than
// reasoning about the string.
func TestFailureCode_SnapshotTooOldIsRetriedByTheRealDriver(t *testing.T) {
	t.Parallel()
	code := FailureCode(mvcc.ErrSnapshotTooOld)
	asDriverSaw := &db.Neo4jError{Code: code, Msg: mvcc.ErrSnapshotTooOld.Error()}
	if !neo4j.IsRetryable(asDriverSaw) {
		t.Fatalf("the driver would NOT retry %q; a revoked snapshot succeeds on retry "+
			"with a fresh one, so it must be transient", code)
	}
	if got := asDriverSaw.Classification(); got != "TransientError" {
		t.Fatalf("the driver classifies %q as %q, want TransientError", code, got)
	}
	if isClientFaultErr(mvcc.ErrSnapshotTooOld) {
		t.Fatal("a revoked snapshot is reported as a client fault")
	}
}
