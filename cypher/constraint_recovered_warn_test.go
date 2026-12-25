package cypher_test

// constraint_recovered_warn_test.go — regression for #1918 / #1981: an engine
// over a reopened store that has durable constraints enforces them rather than
// silently dropping them. Uses the harness helpers from
// constraint_durability_test.go. (The old engine's auto-registration warning
// went with its recovery API, rmp #3532.)

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

func TestNewEngineWithStore_AutoEnforcesRecoveredConstraints(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "store")

	// Cycle 1: declare a UNIQUE constraint so it is durable.
	if err := cdCycle(t, dir, false, `CREATE CONSTRAINT u FOR (n:User) REQUIRE n.email IS UNIQUE`); err != nil {
		t.Fatalf("declare constraint: %v", err)
	}

	// Reopen: recovery re-surfaces the durable constraint, and the engine over
	// the reopened store enforces it without the caller threading it through.
	o, eng := portDOpen(t, dir)
	defer portDClose(t, o, eng)
	if len(eng.Constraints()) == 0 {
		t.Fatal("expected recovered constraints")
	}

	// Enforcement must be ACTIVE: a duplicate email is rejected (#1981).
	ctx := context.Background()
	if err := drainWrite(eng.RunInTx(ctx, `CREATE (:User {email:'a@b.com'})`, nil)); err != nil {
		t.Fatalf("first insert should succeed: %v", err)
	}
	if err := drainWrite(eng.RunInTx(ctx, `CREATE (:User {email:'a@b.com'})`, nil)); err == nil {
		t.Fatal("BYPASS: duplicate email accepted — recovered UNIQUE constraint not enforced")
	}
}

// drainWrite drains a write Result and returns the error surfaced by Run or the
// lazy stream (Volcano evaluation defers errors to the first pull).
func drainWrite(r *cypher.Result, e error) error {
	if e != nil {
		return e
	}
	if r == nil {
		return nil
	}
	for r.Next() { // drain to surface the lazy error / commit
	}
	err := r.Err()
	if cerr := r.Close(); err == nil {
		err = cerr // the commit's verdict arrives on Close
	}
	return err
}
