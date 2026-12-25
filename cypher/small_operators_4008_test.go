package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestManySmallOperatorsFitTheStatementLimit: a statement is charged for what its
// operators hold (rmp #4008). Each of the 1,600 clauses has an Eager that keeps one row,
// and the statement fits in 208 MiB; when each drew 256 KiB at least, it needed more than
// 384. The rows share the relationships in them, which count in each (rmp #4123).
func TestManySmallOperatorsFitTheStatementLimit(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxStatementMemory: 256 << 20})
	if err := finishShape(e.RunInTx(t.Context(), "CREATE (:A)", nil)); err != nil {
		t.Fatal(err)
	}
	if err := finishShape(e.RunInTx(t.Context(), shapeNamed("merge relationship").text(1600), nil)); err != nil {
		t.Fatal(err)
	}
}
