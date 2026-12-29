package cypher_test

// bound_entities_3841_test.go — entities a pattern binds or finds bound.
//
//   - rmp #3841: a named path holds its hops in pattern order, whatever their kinds.
//   - rmp #3842: an undirected hop matches a relationship bound before it in both
//     directions, and a subquery sees the relationship the outer query bound.
//   - rmp #3843: a number is never taken for the node or relationship whose id it
//     equals.
//
// The random shapes are in internal/testfw/algo/cypherpaths (mixed_test.go).
//
// Layer: short.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// twoCycle is a -[:R]-> b -[:S]-> a. The ids of its entities are 1 and 2, as are the
// values of k and w.
const twoCycle = "CREATE (a:A {k: 1})-[:R {w: 1}]->(b:B {k: 2}), (b)-[:S {w: 2}]->(a)"

// wantType is the answer of a statement that must fail with InvalidArgumentType.
const wantType = "InvalidArgumentType"

// wantConflict is the answer of a statement that the analysis must refuse, as it knows
// that the value is no entity (rmp #3896).
const wantConflict = "VariableTypeConflict"

// checkAnswers runs each statement on a graph of its own and compares its rows, in
// any order, with columns separated by |; rows are separated by a space and a
// semicolon.
func checkAnswers(t *testing.T, setup string, cases [][2]string) {
	t.Helper()
	for _, c := range cases {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			eng := deletedRelEngine(t, setup)
			var rows []string
			res, err := eng.RunAny(context.Background(), c[0], nil)
			if err == nil {
				for res.Next() {
					cells := make([]string, len(res.Columns()))
					for i := range cells {
						cells[i] = res.ValueAt(i).String()
					}
					rows = append(rows, strings.Join(cells, "|"))
				}
				err = res.Err()
				if cerr := res.Close(); err == nil {
					err = cerr
				}
			}
			if c[1] == wantType || c[1] == wantConflict {
				if err == nil || !strings.Contains(err.Error(), c[1]) {
					t.Errorf("rows %v, error %v, want %s", rows, err, c[1])
				}
				return
			}
			slices.Sort(rows)
			if got := strings.Join(rows, " ;"); err != nil || got != c[1] {
				t.Errorf("rows %q, error %v, want %q", got, err, c[1])
			}
		})
	}
}

func TestMixedPath_3841(t *testing.T) {
	testfw.Begin(t).Parallel()
	const ks = "[n IN nodes(p) | n.k]"
	checkAnswers(t, twoCycle, [][2]string{
		{"MATCH p = (:A)-[*1..1]->()-->(:A) RETURN " + ks, "[1, 2, 1]"},
		{"MATCH p = (:A)-->()-[*1..1]->(:A) RETURN length(p)", "2"},
		{"MATCH p = (:A)-->()-[*1..1]->(:A) RETURN length(p), " + ks + ", [r IN relationships(p) | r.w]", "2|[1, 2, 1]|[1, 2]"},
		{"MATCH p = (:A)<-[*1..1]-()<--(:A) RETURN " + ks + ", [r IN relationships(p) | r.w]", "[1, 2, 1]|[2, 1]"},
		{"MATCH p = (:A)-[*0..0]->()-->()-[*1..1]->() RETURN " + ks, "[1, 2, 1]"},
		{"MATCH p = (:A)-->()-[*0..0]->()-->() RETURN " + ks, "[1, 2, 1]"},
		// Where the path is read.
		{"MATCH p = (:A)-->()-[*1..1]->(:A) WHERE length(p) = 2 RETURN count(p)", "1"},
		{"MATCH p = (:A)-->()-[*1..1]->(:A) WITH collect(p) AS ps RETURN size(ps), [n IN nodes(ps[0]) | n.k]", "1|[1, 2, 1]"},
		{"MATCH (z:B), p = (:A)-[*1..1]->()-->() RETURN z.k, " + ks, "2|[1, 2, 1]"},
		{"MATCH (a:A) RETURN [p = (a)-->()-[*1..1]->() | " + ks + "], [p = (a)-[*1..1]->()-->() | " + ks + "]", "[[1, 2, 1]]|[[1, 2, 1]]"},
		{"MATCH (b:B) OPTIONAL MATCH p = (b)-[*1..1]->()-->() RETURN " + ks, "[2, 1, 2]"},
		{"MATCH (b:B) OPTIONAL MATCH p = (b)-->()-[*1..1]->(:C) RETURN p, length(p)", "null|null"},
		{"MATCH (b:B) OPTIONAL MATCH p = (b)-[*1..1]->()-->(:C) RETURN p, length(p)", "null|null"},
		// Named inner variables, and one bound before.
		{"MATCH p = (:A)-[r]->(m)-[s*1..1]->() RETURN r.w, m.k, size(s), " + ks, "1|2|1|[1, 2, 1]"},
		{"MATCH ()-[r:R]->() MATCH p = ()-[r]-()-[*1..1]-() RETURN " + ks, "[1, 2, 1] ;[2, 1, 2]"},
		// In a statement that writes.
		{"MATCH p = (a:A)-->()-[*1..1]->() SET a.z = length(p) RETURN a.z, " + ks, "2|[1, 2, 1]"},
		{"MATCH p = (:A)-[*1..1]->()-->(c) SET c.z = " + ks + " RETURN c.z", "[1, 2, 1]"},
	})
}

func TestBoundRelationshipBothWays_3842(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkAnswers(t, twoCycle, [][2]string{
		{"MATCH ()-[r:R]->() MATCH ()-[r]-() RETURN count(*)", "2"},
		{"MATCH ()-[r:R]->() WITH r MATCH ()-[r]-() RETURN count(*)", "2"},
		{"MATCH ()-[r]-() MATCH ()-[r]-() RETURN count(*)", "8"},
		{"MATCH ()-[r]-() MATCH ()-[r]->() RETURN count(*)", "4"},
		{"MATCH ()-[r:R]->() MATCH (x)-[r]-(y) RETURN x.k, y.k", "1|2 ;2|1"},
		{"MATCH ()-[r:R]->() MATCH (:B)-[r]-(y) RETURN y.k", "1"},
		{"MATCH ()-[r:R]->() CALL { WITH r MATCH ()-[r]-() RETURN count(*) AS c } RETURN c", "2"},
		{"MATCH ()-[q:R]->() UNWIND [q] AS r MATCH ()-[r]-() RETURN count(*)", "2"},
		{"MATCH ()-[r:R]->() WITH [r] AS rs MATCH (x)-[rs*]-(y) RETURN x.k, y.k", "1|2 ;2|1"},
		// In a subquery, r is the relationship of the outer row.
		{"MATCH ()-[r:R]->() RETURN count{ ()-[r]-() }, count{ ()-[r]->() }, exists{ (:B)-[r]->() }", "2|1|false"},
		{"MATCH (a:A)-[r:R]->(b) RETURN exists{ (a)-[r]->() }, exists{ (b)-[r]-() }, exists{ (a)<-[r]-() }", "true|true|false"},
		{"MATCH ()-[r:R]->() RETURN collect{ MATCH (x)-[r]->(y) RETURN y.k }", "[2]"},
		{"MATCH ()-[r:R]->() RETURN count{ ()-[s]-() WHERE NOT exists{ ()-[r]-() } }", "0"},
	})
	checkAnswers(t, "CREATE (a:A {k: 1})-[:R]->(a)", [][2]string{
		{"MATCH ()-[r]->() MATCH ()-[r]-() RETURN count(*)", "1"},
	})
}

func TestNumberIsNoEntity_3843(t *testing.T) {
	testfw.Begin(t).Parallel()
	// Every id a statement below could take for an entity's is 1. The list comes from a
	// variable: the elements of a literal are refused at compile time (rmp #3850).
	for _, stmt := range []string{
		"MATCH (a) RETURN a", "MATCH (a:A) RETURN a", "MATCH (a)-->(b) RETURN b", "MATCH (b)-->(a) RETURN b",
		"MATCH (b), (a) RETURN b", "MATCH (a)-[*1..2]->(b) RETURN b", "MATCH (b)-[*1..2]->(a) RETURN b",
		"OPTIONAL MATCH (a)-->(b) RETURN b", "MATCH (b:B) MATCH p = shortestPath((a)-[*]->(b)) RETURN p",
		"MATCH (b:B) MATCH p = shortestPath((b)-[*]->(a)) RETURN p", "CALL { WITH a MATCH (a) RETURN 1 AS q } RETURN q",
		"CREATE (a)-[:T]->(:C)", "MATCH (b:B) CREATE (b)-[:T]->(a)", "MERGE (a)-[:T]->(:C)", "MATCH (b:B) MERGE (a)-[:R]->(b)",
		"MATCH ()-[a]->() RETURN a", "MATCH ()-[a]-() RETURN a", "MATCH ()-[a*]->() RETURN a",
		"RETURN exists{ (a)-->() }", "RETURN count{ (a)-->() }", "RETURN count{ (a)-->(:B) }", "RETURN exists{ MATCH (a)-->()-->() }",
		"RETURN [(a)-->(b) | b.k]", "RETURN exists{ ()-[a]->() }", "WITH a WHERE (a)-->() RETURN a", "WITH a WHERE exists{ (a)-->() } RETURN a",
		"MATCH (b) WHERE (b)-->(a) RETURN b", "MATCH (b) WHERE (b)-[a]->() RETURN b",
	} {
		checkAnswers(t, twoCycle, [][2]string{{"WITH [1] AS l UNWIND l AS a " + stmt, wantType}})
	}
	checkAnswers(t, twoCycle, [][2]string{
		// Other ways to a value of unknown type.
		{"MATCH (n:A) WITH n.k AS a MATCH (a)-->(b) RETURN b", wantConflict},
		{"MATCH (n:A) WITH id(n) AS a MATCH (a) RETURN a", wantConflict},
		{"MATCH (n) WITH count(n) AS a MATCH (a) RETURN a", wantConflict},
		{"CALL { MATCH (n:A) RETURN n.k AS a } MATCH (a)-->(b) RETURN b", wantConflict},
		{"WITH [1] AS l FOREACH (x IN l | CREATE (x)-[:T]->(:C))", wantType},
		{"UNWIND [[1]] AS rs MATCH ()-[rs*]->() RETURN 1", wantType},
		{"WITH ['x'] AS l UNWIND l AS a MATCH (a) RETURN a", wantType},
		{"MATCH (n:A) WITH [n] AS l UNWIND l AS r MATCH ()-[r]->() RETURN 1", wantType},
		{"MATCH ()-[r:R]->() WITH [r] AS l UNWIND l AS a MATCH (a) RETURN a", wantType},
		{"MATCH (n:A) RETURN [x IN [n, 1] | exists{ (x)-->() }]", wantType},
		{"MATCH (n:A) WITH [1] AS l RETURN [x IN l WHERE (x)-->() | x]", wantType},
		// A value that is an entity, or null, still matches.
		{"MATCH (n:A) UNWIND [n, null] AS a MATCH (a)-->(b) RETURN b.k", "2"},
		{"MATCH (n:A) WITH coalesce(n, 1) AS a MATCH (b)-->(a)-->(c) RETURN b.k, c.k", "2|2"},
		{"MATCH (n:A) WITH collect(n) AS l UNWIND l AS a MATCH (a)-->(b) RETURN b.k", "2"},
		{"UNWIND [null] AS a OPTIONAL MATCH (a)-->(b) RETURN b", "null"},
		{"MATCH (n:A) WITH collect(n) AS l FOREACH (x IN l | CREATE (x)-[:T]->(:C)) RETURN count{ (:A)-->(:C) }", "1"},
		{"UNWIND [1] AS a RETURN count{ MATCH (b) WITH b AS c MATCH (c) RETURN c }", "2"},
		// The body of a subquery reads a node carried in a value.
		{"MATCH (n:A) UNWIND [n] AS a RETURN collect{ MATCH (a)-->(b) RETURN a.k + b.k }, collect{ RETURN a }", "[3]|[(node#1)]"},
		{"MATCH (n:A) RETURN [x IN [n, 1] | count{ MATCH (m) WHERE m.k = x }]", "[0, 1]"},
		// A number returned beside a node stays a number.
		{"CALL { MATCH (n:A) RETURN n UNION ALL UNWIND [1] AS n RETURN n } RETURN n", "(node#1) ;1"},
		{"CALL { UNWIND [1] AS n RETURN n UNION MATCH (n:A) RETURN n } RETURN n", "(node#1) ;1"},
		{"CALL { MATCH (n:A) RETURN n UNION ALL MATCH (n:B) RETURN n } MATCH (n)-->(m) RETURN m.k", "1 ;2"},
	})
}

// TestYieldedNumberIsNoEntity_3843 yields an Integer equal to the id of a node.
func TestYieldedNumberIsNoEntity_3843(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, twoCycle)
	sig := procs.Signature{Namespace: []string{"test"}, Name: "one", Outputs: []procs.NamedType{{Name: "v", Kind: expr.KindInteger}}}
	if err := eng.Procs().Register(sig, func(context.Context, []expr.Value) ([][]expr.Value, error) {
		return [][]expr.Value{{expr.IntegerValue(1)}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"CALL test.one() YIELD v RETURN v", "CALL test.one() YIELD v WITH v AS w RETURN w", "MATCH (n:A) CALL test.one() YIELD v RETURN v + 0"} {
		if got := projectionRows(t, eng, stmt); !slices.Equal(got, []string{"1"}) {
			t.Errorf("%s = %v, want the number 1", stmt, got)
		}
	}
}
