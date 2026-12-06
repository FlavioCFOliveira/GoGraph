package cypher_test

// apply_subquery_test.go — EXISTS { … } next to CALL { … } (T727).
//
// The engine handles CALL procedure(…) YIELD via *ir.ProcedureCall and the
// CALL { … } inline subquery via *ir.CallSubquery (rmp #2046); the CALL { … }
// and COLLECT { … } behaviour is covered in call_collect_subquery_test.go.
// CALL { } IN TRANSACTIONS OF n ROWS is covered in in_transactions_test.go (rmp #3201).
//
// Placeholder tests for the then-unsupported constructs used to live here and
// in collect_subquery_test.go, call_in_transactions_test.go and
// call_in_transactions_rollback_test.go. Every one of them ended in an
// unconditional t.Skip after a body that never asserted, so none of them could
// fail whatever the engine did. They were deleted under rmp #2709.

import (
	"context"
	"testing"
)

// TestCallSubquery_ExistsVsCall asserts that EXISTS { … }, lowered to SemiApply
// and executed by exec.SemiApply, and an uncorrelated CALL { … } over the same
// graph each return exactly one aggregate row.
func TestCallSubquery_ExistsVsCall(t *testing.T) {
	t.Parallel()
	eng := newSemiApplyGraph(t) // reuse graph from semi_apply_exists_test.go

	// EXISTS works.
	res, err := eng.Run(context.Background(),
		`MATCH (n:Person) WHERE EXISTS { (n)-[]->(m) } RETURN count(*) AS c`, nil)
	if err != nil {
		t.Fatalf("EXISTS query failed unexpectedly: %v", err)
	}
	rows := collectRecords(t, res)
	if len(rows) != 1 {
		t.Errorf("EXISTS count: got %d rows, want 1", len(rows))
	}

	// CALL { } runs its body once for the single driving row.
	callRes, err := eng.Run(context.Background(),
		`CALL { MATCH (n:Person) RETURN count(*) AS c } RETURN c`, nil)
	if err != nil {
		t.Fatalf("CALL { } query failed: %v", err)
	}
	if rows := collectRecords(t, callRes); len(rows) != 1 {
		t.Errorf("CALL { } count: got %d rows, want 1", len(rows))
	}
}
