package portalbase

import (
	"context"
	"errors"
	"testing"
)

// TestCheckRestored: the restoration check Q100's Verify relies on passes on
// the baseline graph and fails on anything left in the write namespace.
func TestCheckRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := questionFixture(t)
	if err := s.checkRestored(ctx); err != nil {
		t.Fatalf("baseline graph: %v", err)
	}
	write := func(q string) {
		t.Helper()
		r, err := s.engine.RunInTx(ctx, q, nil)
		if err == nil {
			err = errors.Join(r.Err(), r.Close())
		}
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, c := range []struct{ do, undo string }{
		{"CREATE (:" + writeLabel + " {key: 'x'})", "MATCH (f:" + writeLabel + ") DELETE f"},
		{"MATCH (c:Contract) WITH c ORDER BY c.contractId LIMIT 1 SET c.reviewStatus = 'open'",
			"MATCH (c:Contract) WHERE c.reviewStatus IS NOT NULL REMOVE c.reviewStatus"},
		{"MATCH (c:Contract) WITH c ORDER BY c.contractId LIMIT 1 CREATE (c)-[:" + writeRelType + "]->(c)",
			"MATCH ()-[r:" + writeRelType + "]->() DELETE r"},
		{"CREATE (:Contract {contractId: '" + writeIDPrefix + "0-0', publicationDate: date('2024-01-01'), price: 1.0, year: 2024})",
			"MATCH (c:Contract) WHERE c.contractId STARTS WITH '" + writeIDPrefix + "' DELETE c"},
	} {
		write(c.do)
		if err := s.checkRestored(ctx); !errors.Is(err, ErrMismatch) {
			t.Errorf("after %s: checkRestored = %v, want ErrMismatch", c.do, err)
		}
		write(c.undo)
		if err := s.checkRestored(ctx); err != nil {
			t.Errorf("after %s: %v", c.undo, err)
		}
	}
}
