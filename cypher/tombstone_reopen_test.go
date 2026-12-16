package cypher_test

// tombstone_reopen_test.go — the observable node-deletion durability bug,
// reproduced through the PUBLIC Cypher engine across store reopens. This is
// the GoGraph-level analogue of the Groadmap `rmp graph` symptom: each
// open→run→checkpoint→close block is a separate process that reopens the
// store from disk, so a non-durable tombstone resurrects the deleted node.
//
// The existing Cypher delete tests run inside a SINGLE engine, where
// AllNodesScan filters tombstoned ids regardless of durability — they
// cannot see this bug. This test discards the engine and graph between
// every step and reopens from disk before asserting.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store"
)

// runCypherCheckpointClose runs each query on the engine over st (Close
// commits the write transaction), then checkpoints, closes and reopens the
// store — exactly one `rmp graph` command's lifecycle.
func runCypherCheckpointClose(t *testing.T, st *portIStore, queries ...string) {
	t.Helper()
	eng := st.eng
	ctx := context.Background()
	for _, q := range queries {
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("RunAny(%q): %v", q, err)
		}
		for res.Next() { // intentional drain to run the write to completion
		}
		if rerr := res.Err(); rerr != nil {
			_ = res.Close()
			t.Fatalf("result error for %q: %v", q, rerr)
		}
		if cerr := res.Close(); cerr != nil { // Close commits the write transaction
			t.Fatalf("Close(%q): %v", q, cerr)
		}
	}
	portDCheckpoint(t, st.o)
	st.Reopen()
}

// TestCypher_DeleteSurvivesReopen drives CREATE → DETACH DELETE → count
// across three store reopens and asserts the deleted node does not return.
func TestCypher_DeleteSurvivesReopen(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	ctx := context.Background()

	runCypherCheckpointClose(t, st, `CREATE (a:Spec {key:'auth'})`)

	// open 2: MATCH (n) DETACH DELETE n
	runCypherCheckpointClose(t, st, `MATCH (n) DETACH DELETE n`)

	// open 3: MATCH (n) RETURN count(n) ⇒ 0, and id(n) returns no rows.
	eng3 := st.eng

	cnt, err := eng3.RunAny(ctx, `MATCH (n) RETURN count(n) AS c`, nil)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	rows := collectRecords(t, cnt)
	if len(rows) != 1 {
		t.Fatalf("count query returned %d rows, want 1", len(rows))
	}
	mustInt(t, "count(n)", rows[0]["c"], 0)

	idq, err := eng3.RunAny(ctx, `MATCH (n) RETURN id(n) AS i, labels(n) AS l`, nil)
	if err != nil {
		t.Fatalf("id query: %v", err)
	}
	if n := countRows(t, idq); n != 0 {
		t.Fatalf("MATCH (n) RETURN id(n) returned %d rows, want 0 — a stripped-label ghost survived", n)
	}
}

// TestCypher_DeleteThenRecreateAcrossReopen deletes a node in one reopen and
// re-creates the same label/property in a later reopen; the graph must hold
// exactly one live node, never zero (ghost-blocked) or two (duplicate).
func TestCypher_DeleteThenRecreateAcrossReopen(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	ctx := context.Background()

	runCypherCheckpointClose(t, st, `CREATE (a:Spec {key:'auth'})`)

	runCypherCheckpointClose(t, st, `MATCH (n {key:'auth'}) DETACH DELETE n`)

	runCypherCheckpointClose(t, st, `CREATE (a:Spec {key:'auth'})`)

	eng4 := st.eng
	cnt, err := eng4.RunAny(ctx, `MATCH (n:Spec) RETURN count(n) AS c`, nil)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	rows := collectRecords(t, cnt)
	mustInt(t, "count(:Spec)", rows[0]["c"], 1)
}
