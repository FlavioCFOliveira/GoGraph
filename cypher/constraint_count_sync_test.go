package cypher_test

// constraint_count_sync_test.go — regression for #1917: Engine.Constraints
// must reflect a just-created constraint. The count is now flipped inside the
// ApplyAtomically barrier (atomically with registration) rather than only on a
// deferred call after the writer lock is released, closing the window in which
// a concurrent checkpoint could see the constraint registered but the count
// stale. The crash-window itself is exercised by the checkpoint crash tests;
// this guards the end-state.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func TestCreateConstraint_HasConstraintsSynced(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	ctx := context.Background()

	if len(eng.Constraints()) > 0 {
		t.Fatal("fresh graph must report no constraints")
	}
	if _, err := eng.Run(ctx, `CREATE CONSTRAINT u FOR (n:User) REQUIRE n.email IS UNIQUE`, nil); err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}
	if len(eng.Constraints()) == 0 {
		t.Fatal("Engine.Constraints must be true after CREATE CONSTRAINT")
	}

	if err := runDDL(ctx, eng, `DROP CONSTRAINT u`); err != nil {
		t.Fatalf("DROP CONSTRAINT: %v", err)
	}
	if len(eng.Constraints()) > 0 {
		t.Fatal("Engine.Constraints must be false after the last constraint is dropped")
	}
}
