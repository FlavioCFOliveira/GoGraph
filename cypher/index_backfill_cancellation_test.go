package cypher

// index_backfill_cancellation_test.go — regression coverage for rmp #1872
// (2026-07-02 production-readiness audit round 2, follow-up to #1869):
// "CREATE INDEX/CONSTRAINT backfill and validation scans have incomplete or
// missing cancellation polling".
//
// The in-memory backfills and the validation scan whose cancellation polling
// it pinned (processRange, backfillNodeBTreeIndex*, scanLabelProperty) belonged
// to the engine deleted by D642; the paged engine builds indexes and validates
// constraints in the store. What remains is the end-to-end check that CREATE
// CONSTRAINT ... IS NOT NULL completes under a live context.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// indexBackfillTestKey generates a distinct node key, matching
// seedLabeledNamed's own "k<i>" convention (index_binding_parallel_test.go).
func indexBackfillTestKey(i int) string {
	return fmt.Sprintf("k%d", i)
}

// drainIndexBackfillResult drains and closes a Result, returning the first
// error encountered (from iteration or Close), local to this file so it does
// not depend on any sibling _test.go file's own drain helper.
func drainIndexBackfillResult(res *Result) error {
	for res.Next() {
	}
	err := res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return err
}

// TestCreateConstraint_NotNull_EndToEnd_StillWorks is an end-to-end sanity
// check (not a cancellation test) that CREATE CONSTRAINT ... IS NOT NULL
// still functions correctly through the full engine after scanLabelProperty's
// signature change — a live context must not spuriously trip the new check.
func TestCreateConstraint_NotNull_EndToEnd_StillWorks(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < 100; i++ {
		key := indexBackfillTestKey(i)
		if err := g.SetNodeLabel(key, "Acct"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if err := g.SetNodeProperty(key, "email", lpg.StringValue(key+"@example.com")); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	e := NewEngine(g)

	res, err := e.Run(context.Background(), `CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL`, nil)
	if err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}
	if derr := drainIndexBackfillResult(res); derr != nil {
		t.Fatalf("drain result: %v", derr)
	}
}
