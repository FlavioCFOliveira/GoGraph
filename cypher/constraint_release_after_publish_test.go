package cypher

// constraint_release_after_publish_test.go — a rolled-back transaction neither
// releases a UNIQUE value it vacated nor keeps one it reserved (rmp #3128). The
// old engine's commit-decision seam, through which the release-before-publish
// window was driven, was deleted with that engine (D645).
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

// TestConstraintUnique_RollbackReleasesNothingAndLeaksNothing: a rolled-back
// transaction frees no value it vacated, and keeps no value it reserved.
func TestConstraintUnique_RollbackReleasesNothingAndLeaksNothing(t *testing.T) {
	t.Parallel()
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		ctx := context.Background()
		eng, _, _ := straddleEngine(t, walBacked)
		for _, q := range []string{
			`CREATE (:P {id: 1, s: 'old'})`,
			`CREATE CONSTRAINT c FOR (n:P) REQUIRE n.s IS UNIQUE`,
		} {
			if err := straddleRun(eng, q); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, tx, `MATCH (n:P {id: 1}) SET n.s = 'new'`)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := straddleRun(eng, `CREATE (:P {id: 2, s: 'new'})`); err != nil {
			t.Fatalf("'new' stayed reserved after the rollback: %v", err)
		}
		if err := straddleRun(eng, `CREATE (:P {id: 3, s: 'old'})`); !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("'old' was released by a rolled-back transaction: want a constraint violation, got %v", err)
		}
	})
}
