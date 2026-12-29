package cypher

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// live_adjacency_test.go — rmp #2883: forward traversal in a write statement
// reads the transaction's own view. The in-memory engine's live-run journal, its
// whole-graph CSR pair control arm and their structural counters were deleted
// with that engine (D642); the isolation contract remains.

// newLiveTestEngine returns an engine over a directed multigraph.
func newLiveTestEngine(t *testing.T) *Engine {
	t.Helper()
	return NewEngine(lpgtest.StringFloat64(t))
}

// liveWrite runs a statement as an autocommit write and returns its rows.
func liveWrite(t *testing.T, eng *Engine, q string) []string {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%s): %v", q, err)
	}
	return liveDrain(t, res, q)
}

// liveExec runs a statement inside an explicit transaction and returns its rows.
func liveExec(t *testing.T, tx *ExplicitTx, q string) []string {
	t.Helper()
	res, err := tx.Exec(q, nil)
	if err != nil {
		t.Fatalf("Exec(%s): %v", q, err)
	}
	return liveDrain(t, res, q)
}

func liveDrain(t *testing.T, res *Result, q string) []string {
	t.Helper()
	defer func() { _ = res.Close() }()
	var out []string
	for res.Next() {
		var sb strings.Builder
		for i := range res.Columns() {
			if i > 0 {
				sb.WriteByte('|')
			}
			if v := res.ValueAt(i); v != nil {
				sb.WriteString(v.String())
			} else {
				sb.WriteString("<nil>")
			}
		}
		out = append(out, sb.String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err(%s): %v", q, err)
	}
	return out
}

// seedHub creates one :Hub {id: 0} with a :LINK to each of n :Spoke nodes, plus
// an unrelated chain of :Other nodes so the graph is materially larger than the
// hub's neighbourhood.
func seedHub(t *testing.T, eng *Engine, n int) {
	t.Helper()
	liveWrite(t, eng, "CREATE INDEX FOR (n:Hub) ON (n.id)")
	liveWrite(t, eng, "CREATE INDEX FOR (n:Spoke) ON (n.id)")
	liveWrite(t, eng, fmt.Sprintf(
		"CREATE (h:Hub {id: 0}) WITH h UNWIND range(0, %d) AS i CREATE (h)-[:LINK]->(:Spoke {id: i})", n-1))
	liveWrite(t, eng, "UNWIND range(0, 199) AS i CREATE (:Other {id: i})-[:NEXT]->(:Other {id: i + 1000})")
}

// liveCountStmt counts a node's forward neighbours from inside a WRITE
// statement, so the traversal is planned on the write path. %d is the Spoke id
// whose neighbours are counted; -1 selects the hub.
func liveCountStmt(spoke int) string {
	anchor := "(:Hub {id: 0})"
	if spoke >= 0 {
		anchor = fmt.Sprintf("(:Spoke {id: %d})", spoke)
	}
	return "MATCH " + anchor + "-[:LINK]->(s) WITH count(s) AS c CREATE (:Probe {c: c}) RETURN c"
}

// TestLiveExpand_Isolation: a write transaction's live traversal does not see
// another transaction's uncommitted writes, still sees an edge another
// transaction deleted and committed after it began, and sees its own writes.
//
// The own-write step writes a DIFFERENT node's adjacency from the one the other
// transactions wrote: writing the hub after a later commit changed it is a
// write-write conflict, which MVCC correctly refuses.
func TestLiveExpand_Isolation(t *testing.T) {
	t.Parallel()
	eng := newLiveTestEngine(t)
	seedHub(t, eng, 10)
	ctx := context.Background()

	a, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Rollback() }()

	if got := liveExec(t, a, liveCountStmt(-1)); !slices.Equal(got, []string{"10"}) {
		t.Fatalf("baseline count = %v, want [10]", got)
	}

	// Another transaction's UNCOMMITTED write: invisible to A.
	b, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	liveExec(t, b, "MATCH (h:Hub {id: 0}) CREATE (h)-[:LINK]->(:Spoke {id: 200})")
	if got := liveExec(t, a, liveCountStmt(-1)); !slices.Equal(got, []string{"10"}) {
		t.Fatalf("another transaction's uncommitted write leaked: count = %v, want [10]", got)
	}
	if err := b.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Another transaction DELETES an edge A can see, and COMMITS: A still sees it.
	liveWrite(t, eng, "MATCH (:Hub {id: 0})-[r:LINK]->(:Spoke {id: 3}) DELETE r")
	if got := liveExec(t, a, liveCountStmt(-1)); !slices.Equal(got, []string{"10"}) {
		t.Fatalf("an edge deleted by a later commit vanished from A's snapshot: count = %v, want [10]", got)
	}

	// Own uncommitted write: visible to A's next statement.
	if got := liveExec(t, a, liveCountStmt(5)); !slices.Equal(got, []string{"0"}) {
		t.Fatalf("spoke 5 baseline = %v, want [0]", got)
	}
	liveExec(t, a, "MATCH (s:Spoke {id: 5}) CREATE (s)-[:LINK]->(:Spoke {id: 100})")
	if got := liveExec(t, a, liveCountStmt(5)); !slices.Equal(got, []string{"1"}) {
		t.Fatalf("own uncommitted write not visible: count = %v, want [1]", got)
	}

	// The own write stays invisible to everyone else until A commits.
	if got := liveWrite(t, eng, liveCountStmt(5)); !slices.Equal(got, []string{"0"}) {
		t.Fatalf("A's uncommitted write leaked to another statement: count = %v, want [0]", got)
	}
	if got := liveWrite(t, eng, liveCountStmt(-1)); !slices.Equal(got, []string{"9"}) {
		t.Fatalf("committed state count = %v, want [9]", got)
	}
}
