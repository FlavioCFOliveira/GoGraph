package portalbase

import (
	"context"
	"fmt"
)

// The write questions (section G) touch only a reserved namespace that no
// read question reads (docs/benchmarks/portalbase-questions.md § 2.1): the
// label RedFlag, the relationship type FLAGGED_AS, the Contract properties
// reviewStatus and reviewedOn, and contracts whose contractId starts with
// writeIDPrefix. Q100 removes all of it; checkRestored then proves that the
// graph is back to the state the read questions see.
const (
	writeLabel    = "RedFlag"
	writeRelType  = "FLAGGED_AS"
	writeIDPrefix = "bench-"
)

// restoreQueries count what the write namespace may leave behind; each must
// return 0 after Q100.
var restoreQueries = []string{
	"MATCH (f:" + writeLabel + ") RETURN count(f)",
	"MATCH ()-[r:" + writeRelType + "]->() RETURN count(r)",
	"MATCH (c:Contract) WHERE c.contractId STARTS WITH '" + writeIDPrefix + "' RETURN count(c)",
	"MATCH (c:Contract) WHERE c.reviewStatus IS NOT NULL OR c.reviewedOn IS NOT NULL RETURN count(c)",
}

// checkRestored requires the graph to hold exactly the baseline node count
// per label and relationship count per type that PortalBaseQuestions
// recorded, and nothing of the write namespace. It reads through Engine.Run
// and is never measured (a question's check runs in Verify).
func (s *questionState) checkRestored(ctx context.Context) error {
	got, err := graphVolumes(ctx, s.engine)
	if err != nil {
		return err
	}
	if err := checkVolumes("after the write block", got, s.baseline); err != nil {
		return err
	}
	for _, q := range restoreQueries {
		n, err := scalarInt(ctx, s.engine, q)
		if err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("%w: after the write block: %s returned %d, want 0", ErrMismatch, q, n)
		}
	}
	return nil
}
