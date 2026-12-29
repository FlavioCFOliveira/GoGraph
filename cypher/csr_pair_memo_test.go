package cypher

// csr_pair_memo_test.go — a correlated subquery expand answers at its
// statement's snapshot (rmp #3291).
//
// A read transaction whose snapshot predates a topology commit returns its
// snapshot's rows from every outer row, while a newer statement sees the
// commit. The build-count assertions of the old engine's CSR pair memo were
// removed with that memo (D645); the snapshot assertions remain.
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// memoRows is the number of outer rows each subquery query drives.
const memoRows = 32

// memoFixture returns an Engine over memoRows :P nodes on a ring of :R arcs.
func memoFixture(t *testing.T) *Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	if _, err := eng.RunAny(context.Background(),
		fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:P {sid: i})`, memoRows-1), nil); err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	if _, err := eng.RunAny(context.Background(),
		fmt.Sprintf(`MATCH (a:P), (b:P) WHERE b.sid = (a.sid + 1) %% %d CREATE (a)-[:R]->(b)`, memoRows), nil); err != nil {
		t.Fatalf("create arcs: %v", err)
	}
	return eng
}

// resultRows drains res into one string per row.
func resultRows(t *testing.T, res *Result) []string {
	t.Helper()
	defer res.Close()
	cols := res.Columns()
	var out []string
	for res.Next() {
		rec := res.Record()
		row := ""
		for _, c := range cols {
			row += fmt.Sprintf("%v|", rec[c])
		}
		out = append(out, row)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	return out
}

// TestCSRPairMemo_OldSnapshotRows: one statement over memoRows outer rows, at a
// snapshot that predates a topology commit, returns its snapshot's rows — not
// the rows a newer reader sees.
func TestCSRPairMemo_OldSnapshotRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name, query string
	}{
		// Typed: the expand filters on the relationship type.
		{"typed", `MATCH (a:P) CALL { WITH a MATCH (a)-[:R]->(b) RETURN count(b) AS c } RETURN a.sid AS s, c ORDER BY s`},
		// Untyped: the expand reads every relationship.
		{"untyped", `MATCH (a:P) CALL { WITH a MATCH (a)-->(b) RETURN count(b) AS c } RETURN a.sid AS s, c ORDER BY s`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := memoFixture(t)

			// The old reader: its snapshot predates the topology commit below.
			tx, err := eng.BeginReadTx(ctx)
			if err != nil {
				t.Fatalf("BeginReadTx: %v", err)
			}
			defer func() { _ = tx.Rollback() }() // read-only: releases the snapshot

			if _, err := eng.RunAny(ctx, `MATCH (a:P {sid: 0}) CREATE (a)-[:R]->(:Q)`, nil); err != nil {
				t.Fatalf("topology commit: %v", err)
			}
			newer, err := eng.RunAny(ctx, tc.query, nil)
			if err != nil {
				t.Fatalf("newer read: %v", err)
			}
			newerRows := resultRows(t, newer)

			res, err := tx.Exec(tc.query, nil)
			if err != nil {
				t.Fatalf("old-snapshot read: %v", err)
			}
			rows := resultRows(t, res)

			if len(rows) != memoRows {
				t.Fatalf("old-snapshot read returned %d rows, want %d", len(rows), memoRows)
			}
			for i, r := range rows {
				if want := fmt.Sprintf("%d|1|", i); r != want {
					t.Errorf("old-snapshot row %d = %q, want %q (its snapshot predates the extra arc)", i, r, want)
				}
			}
			if newerRows[0] != "0|2|" {
				t.Errorf("newer reader row 0 = %q, want %q: the setup did not commit the extra arc", newerRows[0], "0|2|")
			}
		})
	}
}

// TestCSRPairMemo_StatementsDoNotShare: a fresh statement after a topology
// commit sees the commit.
func TestCSRPairMemo_StatementsDoNotShare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := memoFixture(t)
	const q = `MATCH (a:P) CALL { WITH a MATCH (a)-[:R]->(b) RETURN count(b) AS c } RETURN a.sid AS s, c ORDER BY s`

	first := resultRows(t, memoRun(t, eng, q))
	if first[0] != "0|1|" {
		t.Fatalf("row 0 = %q, want %q", first[0], "0|1|")
	}
	if _, err := eng.RunAny(ctx, `MATCH (a:P {sid: 0}) CREATE (a)-[:R]->(:Q)`, nil); err != nil {
		t.Fatalf("topology commit: %v", err)
	}
	if got := resultRows(t, memoRun(t, eng, q)); got[0] != "0|2|" {
		t.Errorf("statement after the commit row 0 = %q, want %q: a memo outlived its statement", got[0], "0|2|")
	}
}

// memoRun runs q on eng and fails the test on error.
func memoRun(t *testing.T, eng *Engine, q string) *Result {
	t.Helper()
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("run %q: %v", q, err)
	}
	return res
}
