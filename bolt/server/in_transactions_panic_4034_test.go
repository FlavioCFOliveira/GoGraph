package server

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFailure_PanicAfterCommittedBatches pins that a client learns of the batches that
// stay committed when a procedure of the host panics before, in or after a
// CALL { … } IN TRANSACTIONS, and nothing of the panic (rmp #4034).
func TestFailure_PanicAfterCommittedBatches(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name, query, message string
		at                   int
	}{
		{"before", "UNWIND [1, 2, 3] AS i CALL t.step() YIELD a CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 1 ROW RETURN count(*) AS c",
			"failed in batch 1, which was rolled back; 0 earlier batch(es) remain committed", 3}, // the rows are read first
		{"in", "UNWIND [1, 2, 3] AS i CALL { WITH i CALL t.step() YIELD a CREATE (:X) } IN TRANSACTIONS OF 1 ROW RETURN count(*) AS c",
			"failed in batch 3, which was rolled back; 2 earlier batch(es) remain committed", 3},
		{"after", "UNWIND [1, 2] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 1 ROW CALL t.step() YIELD a RETURN a",
			"failed after the last batch; 2 earlier batch(es) remain committed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			eng := cypher.NewEngine(lpgtest.StringFloat64(t))
			calls := 0
			err := eng.Procs().Register(procs.Signature{Namespace: []string{"t"}, Name: "step", Outputs: []procs.NamedType{{Name: "a", Kind: expr.KindInteger}}},
				func(context.Context, []expr.Value) ([][]expr.Value, error) {
					calls++
					if calls == tc.at {
						panic("a secret of the host")
					}
					return [][]expr.Value{{expr.IntegerValue(1)}}, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			f := runToFailure(t, newReadySessionFor(t, eng), tc.query)
			code, message := f.Code, f.Message
			if code != "Neo.DatabaseError.Statement.ExecutionFailed" || !strings.Contains(message, tc.message) || strings.Contains(message, "secret") {
				t.Errorf("%s: %s, want %q and nothing of the panic", code, message, tc.message)
			}
		})
	}
}
