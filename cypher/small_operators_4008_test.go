package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestManySmallOperatorsFitTheStatementLimit: a statement is charged for what its
// operators hold (rmp #4008). Each of the 2,000 clauses has an Eager that keeps one row,
// 83 MiB in all; each drew 256 KiB at least, 333 MiB in all.
func TestManySmallOperatorsFitTheStatementLimit(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxStatementMemory: 256 << 20})
	if err := finishShape(e.RunInTx(t.Context(), "CREATE (:A)", nil)); err != nil {
		t.Fatal(err)
	}
	if err := finishShape(e.RunInTx(t.Context(), shapeNamed("merge relationship").text(2000), nil)); err != nil {
		t.Fatal(err)
	}
}
