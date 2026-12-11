package server

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestFailure_DoubleBarTypeError_3368 pins the Bolt status of a non-STRING or
// mixed operand pair of the GQL concatenation operator ||: the user decision on
// rmp #3368 is a typed TypeError, reported as
// Neo.ClientError.Statement.TypeError with the engine's own message. On the old
// code each query failed to parse, which reported Statement.SyntaxError.
func TestFailure_DoubleBarTypeError_3368(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"RETURN 't' || 1",
		"RETURN 't' || [1]",
		"RETURN [1] || 't'",
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
			f := runToFailure(t, newReadySessionFor(t, eng), q)
			assertFailure(t, f, "Neo.ClientError.Statement.TypeError", `InvalidArgumentType: operator "||" expects two Strings or two Lists`)
		})
	}
}
