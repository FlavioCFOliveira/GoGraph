package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMergePathIsItsOwn_3901 checks that a named MERGE path is made of the elements of
// its own pattern, whatever hops the statement holds before it: every form of the path
// after every form of driving clause.
//
// The path was read from the first hops of the plan below it, which are those of the
// clauses before the MERGE.
func TestMergePathIsItsOwn_3901(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (a:A {i: 0})-[:R {i: 1}]->(b:B {i: 1})-[:S {i: 3}]->(:C {i: 2}), (a)-[:R {i: 2}]->(b)"
	// Each binds a and b.
	drivers := []string{
		"MATCH (a:A), (b:B)",
		"MATCH (a:A)-[]->(b:B)",
		"MATCH (b:B)<-[x]-(a:A)",
		"MATCH (a:A)-[x]-(b:B)",
		"MATCH (a:A)-[*]->(b:B)",
		"MATCH q = (a:A)-[]->(b:B)",
		"MATCH q = (a:A)-[]->(b:B)-[]->()",
		"MATCH (a:A)-[x]->(b:B) WITH a, b",
		"MATCH (a:A) OPTIONAL MATCH (a)-[]->(b:B)",
		"MATCH (a:A) OPTIONAL MATCH (a)-[]->(b:B) OPTIONAL MATCH (b)-[:Z]->()",
		"MATCH (a:A)-[]->(b:B) CREATE (a)-[:T]->(b)",
		"MATCH (a:A)-[]->(b:B) CREATE q = (a)-[:T]->(b)",
		"MATCH (a:A)-[]->(b:B) MERGE (a)-[:T]->(b)",
		"MATCH (a:A)-[]->(b:B) MERGE q = (b)-[:T]->(a)",
		"MATCH (a:A)-[]->(b:B) MERGE q = (b)-[:T]->(:D)",
		"MATCH (a:A)-[]->(b:B) CREATE (a)-[y:T]->(b) DELETE y",
		"CREATE ()-[:T]->() WITH 1 AS one MATCH (a:A)-[]->(b:B)",
	}
	paths := [][2]string{
		{"()-[:S]->()", "1,2|3"},
		{"()-[r:S]->(c)", "1,2|3"},
		{"(b)-[:S]->()", "1,2|3"},
		{"()<-[:S]-(b)", "2,1|3"},
		{"()-[:S]-(b)", "2,1|3"},
		{"(b)-[:S]-()", "1,2|3"},
		{"(a)-[:R {i: 2}]->(b)", "0,1|2"},
		{"(b)<-[:R {i: 2}]-(a)", "1,0|2"},
		{"(b)-[:R {i: 2}]-(a)", "1,0|2"},
		{"(a)-[:R {i: 2}]->()-[:S]->()", "0,1,2|2,3"},
		{"()<-[:S]-()<-[:R {i: 2}]-(a)", "2,1,0|3,2"},
		{"()-[:S]-(b)-[:R {i: 2}]-(a)", "2,1,0|3,2"},
		{"(:C)", "2|"},
		{"(b)-[:N {i: 7}]->(a)", "1,0|7"}, // these are created
		{"(a)<-[:N {i: 7}]-(:D {i: 9})", "0,9|7"},
	}
	const elements = "[n IN nodes(p) | n.i] AS n, [r IN relationships(p) | r.i] AS r"
	tails := []string{"", " WITH p", " MERGE o = (b)-[:M]->(a)"}
	shape := strings.NewReplacer("list ", "", "Integer ", "")
	for d, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			t.Parallel()
			for i, path := range paths {
				// Each path is read by one clause; the drivers take turns.
				stmt := driver + " MERGE p = " + path[0] + tails[(i+d)%len(tails)] + " RETURN DISTINCT " + elements
				part := cypher.NewScope(t)
				got, err := namedRows(deletedRelEngine(part, setup), stmt, true)
				part.End()
				if got = shape.Replace(got); err != nil || got != path[1] {
					t.Errorf("%s\n\tgot  %s, error %v\n\twant %s", stmt, got, err, path[1])
				}
			}
		})
	}
}

// TestMergePathInScopes_3901 checks the path in the clauses that read it and in the
// bodies that hold a MERGE.
func TestMergePathInScopes_3901(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (:A {i: 0})-[:R {i: 1}]->(:B {i: 1})-[:S {i: 3}]->(:C {i: 2})"
	const merge = "MATCH (a:A)-[]->(b) MERGE p = ()-[:S]->() "
	for _, c := range [][2]string{
		{merge + "RETURN type(relationships(p)[0]) AS t, length(p) AS l", `String "S"|Integer 1`},
		{merge + "SET a.z = nodes(p)[1].i RETURN a.z AS z", "Integer 2"},
		{merge + "FOREACH (n IN nodes(p) | SET n.z = 1) RETURN a.z AS a, b.z AS b", "null|Integer 1"},
		{merge + "CREATE q = (a)-[:N]->() RETURN type(relationships(p)[0]) AS p, type(relationships(q)[0]) AS q", `String "S"|String "N"`},
		{merge + "WITH p MATCH (c:C) WHERE c IN nodes(p) RETURN c.i AS i", "Integer 2"},
		{"CALL { " + merge + "RETURN p } RETURN [n IN nodes(p) | n.i] AS n", "list Integer 1,Integer 2"},
		{"MATCH (a:A)-[]->(b) CALL { WITH a MERGE p = (a)-[:N]->(:D {i: 5}) RETURN p } RETURN [n IN nodes(p) | n.i] AS n", "list Integer 0,Integer 5"},
		{"MATCH (a:A)-[x]->(b) DELETE x MERGE p = ()-[:S]->() RETURN type(relationships(p)[0]) AS t", `String "S"`},
	} {
		got, err := namedRows(deletedRelEngine(t, setup), c[0], true)
		if err != nil || got != c[1] {
			t.Errorf("%s\n\tgot  %s, error %v\n\twant %s", c[0], got, err, c[1])
		}
	}
}
