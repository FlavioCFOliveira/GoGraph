package server

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

// TestFailureCode_MemoryErrors_3382 pins the Bolt code of every memory-limit
// error (rmp #3382, with the two #3378 statement-memory errors). Before #3382
// each of them fell through to Neo.DatabaseError.General.UnknownError, so each
// row fails on the old mapping. Every error is wrapped once, as the engine
// returns them, and the client-error ones must also be forwarded verbatim
// (isClientFaultErr), the transient ones not.
func TestFailureCode_MemoryErrors_3382(t *testing.T) {
	t.Parallel()
	const (
		transient = "Neo.TransientError.General.MemoryPoolOutOfMemoryError"
		txOOM     = "Neo.ClientError.General.TransactionOutOfMemoryError"
		limit     = "Neo.ClientError.General.LimitExceeded"
	)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{cypher.ErrMemoryPoolExhausted, transient},
		{cypher.ErrGlobalMemoryExceeded, transient},
		{cypher.ErrStatementMemoryExceeded, txOOM},
		{exec.ErrSortMemoryExceeded, limit},
		{exec.ErrDistinctMemoryExceeded, limit},
		{exec.ErrEagerMemoryExceeded, limit},
		{exec.ErrAggMemoryExceeded, limit},
		{exec.ErrHashJoinMemoryExceeded, limit},
		{exec.ErrProjectionRowTooLarge, limit},
		{cypher.ErrAggregateDistinctMemoryExceeded, limit},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			t.Parallel()
			err := fmt.Errorf("cypher: drain: %w", tc.err)
			if got := FailureCode(err); got != tc.want {
				t.Fatalf("FailureCode(%v) = %q, want %q", err, got, tc.want)
			}
			if wantClient := tc.want != transient; isClientFaultErr(err) != wantClient {
				t.Fatalf("isClientFaultErr(%v) = %v, want %v", err, !wantClient, wantClient)
			}
		})
	}
}
