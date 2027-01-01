package cypher_test

// clause_isolation_3732_test.go — rmp #3732: a statement is evaluated clause by
// clause, so a read is isolated from the writes of a later clause and sees
// every row of an earlier one.
//
// Layer: short.
//
// Every expected count is derived from the clause-at-a-time semantics, not
// observed: a reading clause produces its rows against the graph as the
// preceding clauses left it after ALL their rows, and an updating clause runs
// once per row it receives. The streaming defect each case would expose is
// named in its comment.

import (
	"regexp"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestClauseIsolation_3732(t *testing.T) {
	testfw.Begin(t).Parallel()
	cases := []struct {
		name   string
		setup  []string
		stmt   string
		want   int64 // the statement's single count
		after  string
		wantAf int64 // the committed state
	}{
		{
			// 3 rows x 6 nodes. Streaming: each row's MATCH also saw the
			// nodes the previous rows created, 6 + 12 + 24 = 42.
			name:   "UNWIND then MATCH then CREATE",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE ()"},
			stmt:   "UNWIND range(1, 3) AS x MATCH () CREATE () RETURN count(*) AS c",
			want:   18,
			after:  "MATCH (n) RETURN count(n) AS n",
			wantAf: 24,
		},
		{
			// 14 rows x 6 nodes. Streaming: 6 * (2^14 - 1) = 98 298.
			name:   "fourteen rows do not grow exponentially",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE ()"},
			stmt:   "UNWIND range(1, 14) AS x MATCH () CREATE () RETURN count(*) AS c",
			want:   84,
			after:  "MATCH (n) RETURN count(n) AS n",
			wantAf: 90,
		},
		{
			// 6 x 6 pairs. Streaming: the inner scan grew by one node per row.
			name:   "cartesian MATCH then CREATE",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE ()"},
			stmt:   "MATCH (a), (b) CREATE () RETURN count(*) AS c",
			want:   36,
			after:  "MATCH (n) RETURN count(n) AS n",
			wantAf: 42,
		},
		{
			// Create3 [3] on six nodes: the first part creates 6 (12 nodes);
			// the second MATCH reads 12, so 6 x 12 = 72 rows and 72 nodes.
			name:   "MATCH CREATE WITH MATCH CREATE",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE ()"},
			stmt:   "MATCH () CREATE () WITH * MATCH () CREATE () RETURN count(*) AS c",
			want:   72,
			after:  "MATCH (n) RETURN count(n) AS n",
			wantAf: 84,
		},
		{
			// Every b has k = 1 when the MATCH reads, so all 36 pairs pass.
			// Streaming: the first row of each b set k = 2, and the later
			// rows' live predicate rejected it, 6 rows.
			name:   "SET does not hide rows from an earlier WHERE",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE (:P {k: 1})"},
			stmt:   "MATCH (a:P), (b:P) WHERE b.k = 1 SET b.k = 2 RETURN count(*) AS c",
			want:   36,
			after:  "MATCH (n:P {k: 2}) RETURN count(n) AS n",
			wantAf: 6,
		},
		{
			// The later MATCH reads after every SET: 6 x 6. Streaming: row N
			// saw N updated nodes, 1 + ... + 6 = 21.
			name:   "a later MATCH sees every row of an earlier SET",
			setup:  []string{"UNWIND range(1, 6) AS i CREATE (:P {k: 1})"},
			stmt:   "MATCH (n:P) SET n.k = 2 WITH n MATCH (m:P) WHERE m.k = 2 RETURN count(*) AS c",
			want:   36,
			after:  "MATCH (n:P {k: 2}) RETURN count(n) AS n",
			wantAf: 6,
		},
		{
			// Both CREATEs precede the MERGE, which then matches k = 2 on
			// both rows. Streaming: row 1's MERGE created a k = 2 node and
			// row 2's MERGE matched two, 3 rows and 3 nodes.
			name:   "MERGE searches after every row of an earlier CREATE",
			stmt:   "UNWIND [1, 2] AS i CREATE (:A {k: i}) WITH i MERGE (b:A {k: 2}) RETURN count(*) AS c",
			want:   2,
			after:  "MATCH (n:A) RETURN count(n) AS n",
			wantAf: 2,
		},
		{
			// 2 rows x 1 relationship. Streaming: row 2's expand saw row 1's
			// new relationship, 1 + 2 = 3 rows.
			name:   "relationship CREATE is isolated from a re-run expand",
			setup:  []string{"CREATE (:T)-[:T]->(:T)"},
			stmt:   "UNWIND range(1, 2) AS x MATCH (a)-[:T]->(b) CREATE (a)-[:T]->(b) RETURN count(*) AS c",
			want:   2,
			after:  "MATCH ()-[r:T]->() RETURN count(r) AS n",
			wantAf: 3,
		},
		{
			// One row creates one :H, so the later MATCH reads 65 :H nodes,
			// all with x = 1. A hash join that built its inner arm before
			// the outer write ran counted 64.
			name:   "equi-join after a write reads after the write",
			setup:  []string{"UNWIND range(1, 64) AS i CREATE (:H {x: 1})"},
			stmt:   "MATCH (a:H) WITH a LIMIT 1 CREATE (:H {x: 1}) WITH a MATCH (b:H) WHERE a.x = b.x RETURN count(*) AS c",
			want:   65,
			after:  "MATCH (n:H) RETURN count(n) AS n",
			wantAf: 65,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _ := storelessEngineWithGraph(t)
			for _, s := range tc.setup {
				autocommit(t, eng, s)
			}
			if got := writeScalar(t, eng, tc.stmt); got != tc.want {
				t.Errorf("%s\nreturned %d, want %d", tc.stmt, got, tc.want)
			}
			if got := readScalar(t, eng, tc.after); got != tc.wantAf {
				t.Errorf("after the statement %q reports %d, want %d", tc.after, got, tc.wantAf)
			}
		})
	}
}

// eagerLine matches an Eager operator line of a rendered plan, and not an
// EagerAggregation.
var eagerLine = regexp.MustCompile(`(?m)\bEager$`)

// TestClauseIsolationPlacement_3732 pins where the isolation barrier goes: only
// where a read and a later write (or a write and a later read) conflict. The
// common bulk-write shapes stream as before; an Eager there would materialise
// every row and could hit the Eager row cap.
func TestClauseIsolationPlacement_3732(t *testing.T) {
	testfw.Begin(t).Parallel()
	cases := []struct {
		stmt  string
		eager bool
	}{
		{"UNWIND range(1, 3) AS x MATCH () CREATE ()", true},
		{"MATCH (a), (b) CREATE ()", true},
		{"MATCH (a:P), (b:P) WHERE b.k = 1 SET b.k = 2", true},
		{"MERGE (a:A) WITH a MATCH (b:A) RETURN count(*) AS c", true},
		// The leaf scan and its own predicate are stable.
		{"MATCH (n:P) WHERE n.k = 1 SET n.k = 2", false},
		{"MATCH (n) CREATE (n)-[:R]->(:X)", false},
		// Node reads cannot see a created relationship.
		{"MATCH (a:Person), (b:Person) CREATE (a)-[:KNOWS]->(b)", false},
		// A created :X is invisible to a :Y read.
		{"UNWIND [1, 2] AS r CREATE (n:X {id: r}) WITH n, r MATCH (m:Y {id: r}) CREATE (n)-[:R]->(m)", false},
		{"MATCH (n) DETACH DELETE n", false},
		{"MATCH (a)-[r:R]->(b) SET r.w = 1", false},
		{"UNWIND [1, 2] AS r MERGE (n:X {id: r})", false},
	}
	eng, _ := storelessEngineWithGraph(t)
	for _, tc := range cases {
		plan, err := eng.ExplainLogical(tc.stmt, nil)
		if err != nil {
			t.Fatalf("explain %q: %v", tc.stmt, err)
		}
		if got := eagerLine.MatchString(plan); got != tc.eager {
			t.Errorf("%s\nEager planned = %v, want %v:\n%s", tc.stmt, got, tc.eager, plan)
		}
	}
}
