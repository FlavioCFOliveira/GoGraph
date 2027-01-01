package cypherdiff_test

// regress_3778_test.go — fixed statements for the defects the model differential
// found in rmp #3669: relationship uniqueness across comma-separated paths
// (#3778), MERGE (#3779, #3780, #3781) and entity reads in deleting statements
// (#3782). Every expected result is derived from openCypher 9 and the CIPs.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// step is one statement of a fixed scenario and its expected rows, rendered by
// cyphergen.Render, columns joined by "|", rows by ";". wantErr, when non-empty,
// is a fragment of the error the statement must fail with instead.
type step struct {
	q, want, wantErr string
}

func runSteps(t *testing.T, eng *cypher.Engine, steps []step) {
	t.Helper()
	for _, s := range steps {
		_, rows, err := drain(eng.RunInTxAny(context.Background(), s.q, nil))
		if s.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), s.wantErr) {
				t.Errorf("%s: error %v, want one holding %q", s.q, err, s.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", s.q, err)
			continue
		}
		got := make([]string, len(rows))
		for i, row := range rows {
			cols := make([]string, len(row))
			for j, v := range row {
				cols[j] = cyphergen.Render(v)
			}
			got[i] = strings.Join(cols, "|")
		}
		if g := strings.Join(got, ";"); g != s.want {
			t.Errorf("%s\n got %q\nwant %q", s.q, g, s.want)
		}
	}
}

func newMemEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	return eng
}

// TestRelationshipUniquenessCommaPaths requires that one relationship never bind
// two relationship patterns of a MATCH, whatever the comma-separated paths share
// (openCypher 9, Uniqueness), and that separate MATCH clauses stay independent
// (rmp #3778).
func TestRelationshipUniquenessCommaPaths(t *testing.T) {
	testfw.Begin(t)
	t.Run("one relationship", func(t *testing.T) {
		testfw.Begin(t)
		eng := newMemEngine(t)
		runSteps(t, eng, []step{{q: "CREATE (:L {p: 1})-[:T]->(:L {p: 2})"}})
		for _, q := range []string{
			"MATCH (a)-[r1]->(b), (c)<-[r2]-(d) RETURN count(*)",
			"MATCH (a)-[r1]-(b), (c)<-[r2]-(d) RETURN count(*)",
			"MATCH (a)-[r1:T]-(b:L), (c:L)<-[r2]-(d:L) RETURN count(*)",
			"MATCH (x:L)-[r1:T]->(n), (y:L)-[r2:T]->(n) RETURN count(*)",
			"MATCH (x:L)-[:T*1]->(n), (y:L)-[:T*1]->(n) RETURN count(*)",
			"MATCH (x:L)-[:T*1]->(n), (y:L)-[:T]->(n) RETURN count(*)",
			"MATCH (x:L)-[:T]->(n), (y:L)-[:T*1..2]->(m) RETURN count(*)",
			"MATCH (x:L)-[:T*1]->(n), (x)-[:T]->(m) RETURN count(*)",
			"MATCH (x:L)-[:T*1]->(n), (x)-[:T*1]->(m) RETURN count(*)",
			"MATCH (a)-[r1]->(b), (c)-[r2]->(d) WHERE a.p = c.p RETURN count(*)",
			"MATCH (a)-[r1]->(b), (c)-[r2]->(d) DELETE r1 RETURN count(*)",
			"OPTIONAL MATCH (a)-[r1]->(b), (c)-[r2]->(d) RETURN count(r1)",
			"MATCH (z) OPTIONAL MATCH (a)-[r1]->(b), (c)-[r2]->(d) RETURN count(r1)",
			"MATCH (z) OPTIONAL MATCH (z)-[r1]->(b), (z)-[r2]->(d) RETURN count(r1)",
			"MATCH (:L {p: 1}) RETURN COUNT { MATCH (a)-[r]->(b), (c)-[s]->(d) }",
			"MATCH (a:L {p: 1}) WHERE EXISTS { MATCH (a)-[r]->(b), (c)-[s]->(d) } RETURN count(*)",
			"MATCH ()-[r]->() MATCH (a)-[s]->(b), ()-[r]->() RETURN count(*)",
			"MATCH ()-[r]->() WITH r MATCH (a)-[s]->(b), ()-[r]->() RETURN count(*)",
			"MATCH ()-[r]->() WITH r MATCH (a)-[s*]->(b), ()-[r]->() RETURN count(*)",
			"MATCH ()-[r]->() MATCH ()-[s]->() WITH r, s MATCH ()-[r]->(), ()-[s]->() RETURN count(*)",
		} {
			runSteps(t, eng, []step{{q: q, want: "0"}})
		}
		for _, q := range []string{
			"MATCH (a)-[r1]->(b) MATCH (c)-[r2]->(d) RETURN count(*)",
			"MATCH ()-[r]->() WITH r MATCH ()-[r]->() RETURN count(*)",
			"MATCH (x:L {p: 1})-[:T*1]->(n), (x)-[:T*0..1]->(m) RETURN count(*)", // the second path has no hop
		} {
			runSteps(t, eng, []step{{q: q, want: "1"}})
		}
	})
	t.Run("two relationships", func(t *testing.T) {
		testfw.Begin(t)
		runSteps(t, newMemEngine(t), []step{
			{q: "CREATE (:L {p: 1})-[:T]->(:M)<-[:T]-(:L {p: 2})"},
			// The ordered pairs of distinct relationships.
			{q: "MATCH (a)-[r1]->(b), (c)-[r2]->(d) RETURN count(*)", want: "2"},
			{q: "MATCH (a)-[r1]->(b), (c)-[r2]->(b) RETURN count(*)", want: "2"},
			{q: "MATCH (a)-[r1*]->(b), (c)-[r2*]->(b) RETURN count(*)", want: "2"},
			{q: "MATCH (z:M) OPTIONAL MATCH (a)-[r1]->(b), (c)-[r2]->(b) RETURN count(r1)", want: "2"},
			// Three patterns, two relationships.
			{q: "MATCH (a)-[r1]->(b), (c)-[r2]->(d), (e)-[r3]->(f) RETURN count(*)", want: "0"},
			// Both relationships are in the first path.
			{q: "MATCH (a:L)-[:T]-(v)-[:T]-(b), (c)-[q]-(d) RETURN count(*)", want: "0"},
			{q: "MATCH ()-[r]->() WITH collect(r) AS rs MATCH (a)-[rs*]-(b), (a)-[*1]-(d) RETURN count(*)", want: "0"},
		})
	})
	t.Run("bound relationships are adjacent", func(t *testing.T) {
		testfw.Begin(t)
		runSteps(t, newMemEngine(t), []step{
			{q: "CREATE (:L)-[:T]->(:M), (:L)-[:T]->(:M)"},
			{q: "MATCH ()-[r]->(), ()-[s]->() WITH r, s MATCH ()-[r]->()-[s]->() RETURN count(*)", want: "0"},
		})
	})
}

// TestMergeNumericListOnIndexedKey requires MERGE to match or create a node whose
// indexed key holds a list of numbers, which no index seek answers (rmp #3779).
func TestMergeNumericListOnIndexedKey(t *testing.T) {
	testfw.Begin(t)
	eng := newMemEngine(t)
	runSteps(t, eng, []step{
		{q: "CREATE INDEX ixq FOR (n:Q) ON (n.p)"},
		{q: "MERGE (n:Q {p: [1, 2]}) RETURN n.p", want: "[1, 2]"},
		{q: "MERGE (n:Q {p: [1, 2]}) RETURN n.p", want: "[1, 2]"},
		{q: "MERGE (n:Q {p: [1.0, 2]}) RETURN n.p", want: "[1, 2]"}, // 1 = 1.0
		{q: "UNWIND [[1, 2], [3], [3]] AS l MERGE (n:Q {p: l}) RETURN n.p", want: "[1, 2];[3];[3]"},
		{q: "MATCH (n:Q) RETURN count(n)", want: "2"},
		// The same list under a UNIQUE constraint.
		{q: "CREATE CONSTRAINT cu FOR (n:U) REQUIRE n.p IS UNIQUE"},
		{q: "MERGE (n:U {p: [1, 2]}) RETURN n.p", want: "[1, 2]"},
		{q: "MERGE (n:U {p: [1, 2]}) RETURN n.p", want: "[1, 2]"},
	})
	_, _, err := drain(eng.RunInTxAny(context.Background(), "MERGE (n:U {p: [1, 2], q: 1}) RETURN n.p", nil))
	if !errors.Is(err, exec.ErrConstraintViolation) {
		t.Errorf("MERGE of a second :U node holding the list: error %v, want a constraint violation", err)
	}
	runSteps(t, eng, []step{{q: "MATCH (n:U) RETURN count(n)", want: "1"}})
}

// TestMergeEscapedLabelWhitespace requires MERGE to use escaped labels, types and
// keys exactly, in the pattern and in ON CREATE / ON MATCH SET (rmp #3780).
func TestMergeEscapedLabelWhitespace(t *testing.T) {
	testfw.Begin(t)
	runSteps(t, newMemEngine(t), []step{
		{q: "MERGE (n:`m ` {p: 1}) RETURN labels(n)", want: `["m "]`},
		{q: "MERGE (n:`a:b`:`c)`:`{d}`:`e``f` {`k: 1}`: 1}) RETURN labels(n), n.`k: 1}`", want: "[\"a:b\", \"c)\", \"{d}\", \"e`f\"]|1"},
		{q: "MATCH (n:`a:b`:`c)`:`{d}`:`e``f`) RETURN count(n)", want: "1"},
		{q: "MERGE (n:`m `) ON MATCH SET n:`x:y`:`)z`, n.`k=1.b` = 5, n.s = 'a=b' RETURN labels(n), n.`k=1.b`, n.s", want: `["m ", "x:y", ")z"]|5|"a=b"`},
		{q: "MERGE (n:N) ON CREATE SET n:`(q) `, n.` .=:` = 6 RETURN labels(n), n.` .=:`", want: `["N", "(q) "]|6`},
		{q: "MERGE (`n:1`:V) ON CREATE SET `n:1`:W, `n:1`.p = 1 RETURN labels(`n:1`), `n:1`.p", want: `["V", "W"]|1`},
		{
			q:    "MERGE (a:`P(`)-[r:`T: ` {`k y`: 1}]->(b:`Q)`) ON CREATE SET r.`z.z` = 2, b:`w:` RETURN labels(a), type(r), r.`k y`, r.`z.z`, labels(b)",
			want: `["P("]|"T: "|1|2|["Q)", "w:"]`,
		},
		{
			q:    "MERGE (a:`P(`)-[r:`T: ` {`k y`: 1}]->(b:`Q)`) ON MATCH SET r.`z.z` = 3 RETURN r.`z.z`",
			want: "3",
		},
		{
			q:    "MATCH (a:`P(`), (b:`Q)`) MERGE (a)-[r:`T: `]->(b) ON MATCH SET r.`q.=` = 'x' RETURN r.`q.=`",
			want: `"x"`,
		},
		{q: "MATCH (n) RETURN count(n)", want: "6"},
	})
}

// TestMergeMatchesSelfLoop requires MERGE to match an existing self-loop as MATCH
// does: two node patterns may bind one node (rmp #3781).
func TestMergeMatchesSelfLoop(t *testing.T) {
	testfw.Begin(t)
	runSteps(t, newMemEngine(t), []step{
		{q: "CREATE (x:A:B {k: 7})-[:T0]->(x)"},
		{q: "MERGE (n0:B)<-[r:T0]-(:A) RETURN n0.k", want: "7"},
		{q: "MERGE (n0:B)-[r:T0]->(:A) RETURN n0.k", want: "7"},
		{q: "MERGE (n0:B)-[r:T0]-(:A) RETURN n0.k", want: "7"},
		{q: "MATCH (x:A) MERGE (x)<-[r:T0]-(y:B) RETURN y.k", want: "7"},
		{q: "MATCH (x:A) MERGE (y:B)<-[r:T0]-(x) RETURN y.k", want: "7"},
		{q: "MATCH (x:A), (y:B) MERGE (x)<-[r:T0]-(y) RETURN y.k", want: "7"},
		{q: "MATCH (x:A), (y:B) MERGE (x)-[r:T0]-(y) RETURN y.k", want: "7"},
		{q: "MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN count(DISTINCT n), count(r)", want: "1|1"},
		// One loop cannot serve two hops, so the path is created.
		{q: "MERGE (a:A)<-[:T0]-(b:B)<-[:T0]-(c:A) RETURN a.k", want: "null"},
		{q: "MATCH (n) RETURN count(n)", want: "4"},
	})
}

// TestDetachDeleteIDPredicate requires the reads before a DELETE to see the graph
// before it, on every row, and an entity to stay an entity once deleted: id()
// answers, properties raise EntityNotFound (TCK Return2 [15]), and no row shows
// an internal number (rmp #3782).
func TestDetachDeleteIDPredicate(t *testing.T) {
	testfw.Begin(t)
	const loops = "CREATE (x:L {p: 1})-[:T1]->(x), (x)-[:T1]->(x), (x)-[:T1]->(:M {p: 2})"
	const pair = "CREATE (:L {p: 1})-[:T1]->(:M {p: 2})"
	for _, c := range []struct {
		name, setup string
		steps       []step
	}{
		{"id", loops, []step{
			{q: "MATCH (n0:L)-[:T1]-(n1)<-[:T1*1..2]-(n1) WHERE id(n1) <= id(n0) DETACH DELETE n1"},
			{q: "MATCH (n) RETURN labels(n)", want: `["M"]`},
		}},
		{"id fixed hop", loops, []step{
			{q: "MATCH (n0:L)-[:T1]-(n1) WHERE id(n1) = id(n0) DETACH DELETE n1"},
			{q: "MATCH (n) RETURN labels(n)", want: `["M"]`},
		}},
		{"labels", pair, []step{{q: "MATCH (a)-[r]-(b) WHERE labels(b) = ['L'] OR labels(b) = ['M'] DETACH DELETE b RETURN count(*)", want: "2"}}},
		{"label predicate", pair, []step{{q: "MATCH (a)-[r]-(b) WHERE b:L OR b:M DETACH DELETE b RETURN count(*)", want: "2"}}},
		{"type", pair, []step{{q: "MATCH (a)-[r]-(b) WHERE type(r) = 'T1' DETACH DELETE b RETURN count(*)", want: "2"}}},
		{"property", pair, []step{{q: "MATCH (a)-[r]-(b) WHERE b.p > 0 DETACH DELETE b RETURN count(*)", want: "2"}}},
		{"startNode", pair, []step{{q: "MATCH (a)-[r]-(b) WHERE startNode(r) = a DETACH DELETE b RETURN count(*)", want: "1"}}},
		{"projected id", pair, []step{{q: "MATCH (a)-[r]-(b) WITH b, id(b) AS i DETACH DELETE b RETURN count(DISTINCT i)", want: "2"}}},
		{"id after", pair, []step{{q: "MATCH (a)-[r]-(b) WITH a, b, id(a) AS i DETACH DELETE a RETURN sum(id(b)) = sum(i)", want: "true"}}},
		{"alias after", pair, []step{{q: "MATCH (a)-[r]-(b) DETACH DELETE a WITH b AS c RETURN count(DISTINCT id(c))", want: "2"}}},
		{"foreach", pair, []step{{q: "MATCH (a)-[r]-(b) FOREACH (x IN [a] | DETACH DELETE x) RETURN count(DISTINCT id(b))", want: "2"}}},
		{"grouping after", pair, []step{{q: "MATCH (a)-[r]-(b) DETACH DELETE a RETURN count(DISTINCT b), count(b)", want: "2|2"}}},
		{"property after", pair, []step{{q: "MATCH (a)-[r]-(b) DETACH DELETE a RETURN b.p", wantErr: "DeletedEntityAccess"}}},
		{"property after projection", pair, []step{{q: "MATCH (a:L) WITH a DETACH DELETE a RETURN a.p", wantErr: "DeletedEntityAccess"}}},
		{"relationship target", pair, []step{
			// The relationship's internal number is also a node's.
			{q: "MATCH ()-[r]->() DETACH DELETE r"},
			{q: "MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN sum(n.p), count(r)", want: "3|0"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			runSteps(t, newMemEngine(t), append([]step{{q: c.setup}}, c.steps...))
		})
	}
}
