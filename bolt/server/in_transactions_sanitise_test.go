package server

// in_transactions_sanitise_test.go — what a client reads when a
// CALL { … } IN TRANSACTIONS statement fails (rmp #3364, GH #31): the engine's
// batch prefix, then the cause sanitised by the ordinary rules.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

func TestSanitiseErr_InTransactions(t *testing.T) {
	t.Parallel()
	s := &Session{id: "test-session"}
	const (
		inBatch4  = "cypher: CALL { … } IN TRANSACTIONS failed in batch 4, which was rolled back; 3 earlier batch(es) remain committed: "
		afterLast = "cypher: CALL { … } IN TRANSACTIONS failed after the last batch; 2 earlier batch(es) remain committed: "
		generic   = "An internal error occurred. See server logs for details (session: test-session)."
	)
	internal := errors.New("store: open /var/lib/gograph/wal/000001.log: *fs.PathError at wal.go:812")
	conflict := mvcc.NewConflict("node properties", 1<<63, 7, 1<<63+1)

	cases := []struct {
		name string
		err  error
		want string
	}{
		{"client-fault cause keeps its text",
			&cypher.InTransactionsError{Batch: 4, CommittedBatches: 3, Err: cypher.ErrResultRowsExceeded},
			inBatch4 + cypher.ErrResultRowsExceeded.Error()},
		{"internal cause is replaced by the generic text",
			&cypher.InTransactionsError{Batch: 4, CommittedBatches: 3, Err: internal},
			inBatch4 + generic},
		{"failure after the last batch",
			&cypher.InTransactionsError{Batch: 0, CommittedBatches: 2, Err: internal},
			afterLast + generic},
		{"wrapped error is still recognised",
			fmt.Errorf("bolt: run: %w", &cypher.InTransactionsError{Batch: 4, CommittedBatches: 3, Err: internal}),
			inBatch4 + generic},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if code := FailureCode(c.err); code != "Neo.DatabaseError.Statement.ExecutionFailed" {
				t.Fatalf("FailureCode = %s, want Neo.DatabaseError.Statement.ExecutionFailed", code)
			}
			got := s.sanitiseErr(c.err)
			if got != c.want {
				t.Fatalf("sanitiseErr = %q, want %q", got, c.want)
			}
			for _, leak := range []string{"/var/lib", "wal.go", "PathError"} {
				if strings.Contains(got, leak) {
					t.Fatalf("the message discloses %q: %q", leak, got)
				}
			}
		})
	}

	// A serialization-conflict cause keeps the message it had before rmp #3364:
	// the whole error's own text, byte for byte.
	t.Run("conflict cause is unchanged", func(t *testing.T) {
		t.Parallel()
		err := &cypher.InTransactionsError{Batch: 4, CommittedBatches: 3, Err: conflict}
		if got := s.sanitiseErr(err); got != err.Error() {
			t.Fatalf("sanitiseErr = %q, want the error's own text %q", got, err.Error())
		}
	})
}
