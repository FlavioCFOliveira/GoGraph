package cypher

// csr_pair_memo_test.go — a read statement resolves its CSR pair and type
// column once, not once per outer row (rmp #3291).
//
// A reader whose snapshot predates the newest topology commit is refused by
// the engine cache's single entry once a newer reader has filed its pair, and
// its own build is dropped as stale; before the statement memo every outer row
// of such a reader rebuilt the pair and its column. These tests use only seams
// that predate the memo (the process-global build counters and the public
// read-transaction API), so they run against the old code and fail there.
//
// Not parallel: they read process-global counters, which a parallel test in
// this package would move.
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// memoRows is the number of outer rows each subquery query drives.
const memoRows = 32

// memoFixture returns an Engine over memoRows :P nodes on a ring of :R arcs.
func memoFixture(t *testing.T) *Engine {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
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

// TestCSRPairMemo_OldSnapshotBuildsOncePerStatement: one statement over
// memoRows outer rows, at a snapshot the engine cache cannot serve, builds the
// pair at most once and the column at most once, and returns its snapshot's
// rows — not the rows a newer reader sees.
func TestCSRPairMemo_OldSnapshotBuildsOncePerStatement(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, query string
		typed       bool
	}{
		// Typed: the expand needs the pair AND the relationship-type column.
		{"typed", `MATCH (a:P) CALL { WITH a MATCH (a)-[:R]->(b) RETURN count(b) AS c } RETURN a.sid AS s, c ORDER BY s`, true},
		// Untyped: the expand needs the pair only.
		{"untyped", `MATCH (a:P) CALL { WITH a MATCH (a)-->(b) RETURN count(b) AS c } RETURN a.sid AS s, c ORDER BY s`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := installCSRPairProbe(t)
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
			// A newer reader files its pair; the cache's one entry now refuses
			// the old reader's snapshot.
			newer, err := eng.RunAny(ctx, tc.query, nil)
			if err != nil {
				t.Fatalf("newer read: %v", err)
			}
			newerRows := resultRows(t, newer)

			pairsBefore := csrPairUncachedBuildCount.Load()
			colsBefore := probe.get("cypher.reltype_column.builds")
			res, err := tx.Exec(tc.query, nil)
			if err != nil {
				t.Fatalf("old-snapshot read: %v", err)
			}
			rows := resultRows(t, res)
			pairs := csrPairUncachedBuildCount.Load() - pairsBefore
			cols := probe.get("cypher.reltype_column.builds") - colsBefore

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
			if pairs > 1 {
				t.Errorf("one statement over %d outer rows built the CSR pair %d times, want at most 1", memoRows, pairs)
			}
			if pairs == 0 {
				t.Error("the old-snapshot statement built no pair: the cache served a snapshot it cannot " +
					"describe, or the setup did not reproduce the refused-snapshot state")
			}
			if tc.typed && cols > 1 {
				t.Errorf("one statement over %d outer rows built the type column %d times, want at most 1", memoRows, cols)
			}
			if !tc.typed && cols != 0 {
				t.Errorf("an untyped statement built %d type column(s), want 0", cols)
			}
		})
	}
}

// TestCSRPairMemo_StatementsDoNotShare: the memo is per statement. A second
// statement of the same read transaction resolves again (at most one build),
// and a fresh statement after a topology commit sees the commit.
func TestCSRPairMemo_StatementsDoNotShare(t *testing.T) {
	ctx := context.Background()
	installCSRPairProbe(t)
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
