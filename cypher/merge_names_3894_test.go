package cypher_test

// merge_names_3894_test.go — the unnamed elements of a MERGE and what follows them (rmp
// #3894, #3895), and a value that is no entity where a pattern names one (rmp #3896).
//
// Layer: short.

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// unnamedMerges are patterns with an unnamed element, for MATCH (x:A) over [namesSetup].
var unnamedMerges = []struct {
	text string
	rows int // for the one row that drives it
}{
	{"()", 2},
	{"(:Z)", 1},
	{"()-[:R]->()", 1},
	{"()<-[:R]-()", 1},
	{"(:Z)-[:T]->(:Z)", 1},
	{"(x)-[:T]->()", 1},
	{"()-[:T]->(x)", 1},
	{"(:Z {v: 1})<-[:T]-()-[:T]->(:Z {v: 2})", 1},
}

// TestUnnamedMergeElements_3895 crosses the pattern of a MERGE, with and without a path
// name, and the clauses after it. Each case has a graph of its own.
func TestUnnamedMergeElements_3895(t *testing.T) {
	testfw.Begin(t).Parallel()
	tails := []struct{ text, value string }{
		{"RETURN x.k AS k, size([()-[r]->() WHERE r.w > 0 | 1]) AS v", "Integer 2"},
		{"RETURN x.k AS k, COUNT { ()-[:S]->(x) } AS v", "Integer 1"},
		{"RETURN x.k AS k, [(x)-[]->(m:B) | m.k] AS v", "list Integer 2"},
		{"WITH x MATCH ()-[r:S]->(x) RETURN x.k AS k, r.w AS v", "Integer 2"},
		{"WITH x WHERE EXISTS { MATCH ()-[:S]->(x) } RETURN x.k AS k, 1 AS v", "Integer 1"},
		{"WITH x OPTIONAL MATCH (x)-[:S]->(m) RETURN x.k AS k, m AS v", "null"},
		{"CREATE (n:N {i: x.k}) RETURN x.k AS k, n.i AS v", "Integer 1"},
		{"CREATE ()-[r:U {i: x.k}]->() RETURN x.k AS k, r.i AS v", "Integer 1"},
		{"MERGE (:Y1) MERGE p = (:Y2 {j: 5}) RETURN x.k AS k, [n IN nodes(p) | n.j] AS v", "list Integer 5"},
		{"MERGE (:Y1)-[:V]->(:Y1) MERGE (n:Y2 {j: x.k}) RETURN x.k AS k, n.j AS v", "Integer 1"},
		{"FOREACH (i IN [6] | MERGE (:Y1) MERGE (:Y2)-[:V]->(:Y2) SET x.j = i) RETURN x.k AS k, x.j AS v", "Integer 6"},
	}
	for _, p := range unnamedMerges {
		for _, named := range []string{"", "q = "} {
			t.Run("MERGE "+named+p.text, func(t *testing.T) {
				t.Parallel()
				for _, tail := range tails {
					stmt := "MATCH (x:A) MERGE " + named + p.text + " " + tail.text
					want := strings.Join(slices.Repeat([]string{"Integer 1|" + tail.value}, p.rows), " ; ")
					part := cypher.NewScope(t)
					got, err := namedRows(deletedRelEngine(part, namesSetup), stmt, true)
					part.End()
					if err != nil || got != want {
						t.Errorf("%s\n got %s, error %v\nwant %s", stmt, got, err, want)
					}
				}
			})
		}
	}
}

// TestWritesAfterUnnamedMerge_3895 crosses the same patterns with the writes that follow,
// alone and in a FOREACH, and reads what they left in the graph.
func TestWritesAfterUnnamedMerge_3895(t *testing.T) {
	testfw.Begin(t).Parallel()
	writes := []struct{ text, read, want string }{
		{"SET x.j = x.k + y.k, r.j = r.w + 10", "MATCH (n:A)-[r:R]->() RETURN n.j, r.j", "Integer 3|Integer 11"},
		{"SET y:New", "MATCH (n:New) RETURN n.k", "Integer 2"},
		{"SET y = {k: x.k + 8}", "MATCH (n:B) RETURN n.k", "Integer 9"},
		{"SET r += {j: y.k}", "MATCH ()-[r {j: 2}]->() RETURN type(r)", "String \"R\""},
		{"REMOVE y.k", "MATCH (n) WHERE n:A OR n:B RETURN n.k ORDER BY n.k", "Integer 1 ; null"},
		{"CREATE (x)-[:U {i: y.k}]->(:N {i: x.k + y.k})", "MATCH (a:A)-[r:U]->(n:N) RETURN DISTINCT a.k, r.i, n.i", "Integer 1|Integer 2|Integer 3"},
		{"DELETE r", "MATCH (:A)-[r]->(:B) RETURN count(r)", "Integer 0"},
		{"DETACH DELETE y", "MATCH (n) WHERE n:A OR n:B RETURN n.k", "Integer 1"},
		{"FOREACH (i IN [1, 2] | SET x.j = x.k + i)", "MATCH (n:A) RETURN n.j", "Integer 3"},
		{"FOREACH (i IN [y] | SET i.j = x.k + 4)", "MATCH (n) WHERE n.j IS NOT NULL RETURN n.k, n.j", "Integer 2|Integer 5"},
		{"FOREACH (i IN [r] | SET i.j = y.k)", "MATCH ()-[r {j: 2}]->() RETURN type(r)", "String \"R\""},
		{"FOREACH (i IN [1, 2] | CREATE (:N {i: x.k * 10 + i}))", "MATCH (n:N) RETURN DISTINCT n.i ORDER BY n.i", "Integer 11 ; Integer 12"},
		{"FOREACH (i IN [1, 2] | MERGE (:N {i: x.k * 10 + i}))", "MATCH (n:N) RETURN n.i ORDER BY n.i", "Integer 11 ; Integer 12"},
		{"FOREACH (i IN [1, 2] | MERGE (:Q) SET x.j = y.k + i)", "MATCH (n:A) RETURN n.j", "Integer 4"},
		{"FOREACH (i IN [1, 2] | FOREACH (o IN [i * 10] | SET x.j = x.k + o + i))", "MATCH (n:A) RETURN n.j", "Integer 23"},
		{"FOREACH (i IN [r] | DELETE i)", "MATCH (:A)-[r]->(:B) RETURN count(r)", "Integer 0"},
		{"FOREACH (i IN [y] | DETACH DELETE i)", "MATCH (n) WHERE n:A OR n:B RETURN n.k", "Integer 1"},
		{"FOREACH (i IN [y] | REMOVE i.k SET i:New)", "MATCH (n:New) RETURN n.k", "null"},
	}
	for _, p := range unnamedMerges {
		t.Run("MERGE "+p.text, func(t *testing.T) {
			t.Parallel()
			for _, w := range writes {
				stmt := "MATCH (x:A)-[r:R]->(y:B) MERGE " + p.text + " " + w.text
				part := cypher.NewScope(t)
				eng := deletedRelEngine(part, namesSetup)
				_, err := namedRows(eng, stmt, true)
				got := ""
				if err == nil {
					got, err = namedRows(eng, w.read, false)
				}
				part.End()
				if err != nil || got != w.want {
					t.Errorf("%s\n%s\n got %s, error %v\nwant %s", stmt, w.read, got, err, w.want)
				}
			}
		})
	}
}

// TestMergePathOfUnnamed_3894 covers the path a MERGE binds over unnamed elements.
func TestMergePathOfUnnamed_3894(t *testing.T) {
	testfw.Begin(t).Parallel()
	const ks = "[n IN nodes(q) | coalesce(n.k, n.v)] AS v ORDER BY v"
	for _, c := range [][2]string{
		{"MATCH (x:A) MERGE q = () RETURN " + ks, "list Integer 1 ; list Integer 2"},
		{"MATCH (x:A) MERGE q = (:Z {v: 7}) RETURN " + ks, "list Integer 7"},
		{"MERGE q = () RETURN " + ks, "list Integer 1 ; list Integer 2"},
		{"MATCH (x:A) MERGE q = ()-[:R]->() RETURN " + ks, "list Integer 1,Integer 2"},
		{"MATCH (x:B) MERGE q = ()<-[:R]-() RETURN " + ks, "list Integer 2,Integer 1"},
		{"MATCH (x:A) MERGE q = (:Z {v: 7})-[:T]->(:Z {v: 8})<-[:T]-(x) RETURN " + ks, "list Integer 7,Integer 8,Integer 1"},
		{"MATCH (x:A), (y:B) MERGE q = (y)<-[:R]-(x) RETURN " + ks, "list Integer 2,Integer 1"},
		{"MATCH (x:A) MERGE (:Z {v: 7}) MERGE q = (:Z {v: 8}) MERGE (:Z {v: 9}) RETURN " + ks, "list Integer 8"},
		{"MATCH (x:A) MERGE () RETURN *", namesA + " ; " + namesA},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			if got, err := namedRows(deletedRelEngine(t, namesSetup), c[0], true); err != nil || got != c[1] {
				t.Errorf("got %s, error %v, want %s", got, err, c[1])
			}
		})
	}
}

// TestValueAsEntity_3896 crosses an expression that gives no entity, the clause that names
// its value, and the pattern that takes it for an entity.
func TestValueAsEntity_3896(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	exprs := []string{
		"1", "1 + 1", "-n.k", "n.k", "n.k > 0", "NOT true", "'a' + 'b'", "n:A", "[1][0..1]",
		"size([1])", "id(n)", "labels(n)", "coalesce(n.k, 1)", "date()", "date().year",
		"CASE WHEN n.k = 1 THEN 1 ELSE n.k END", "n {.k}", "[x IN [1] | x]", "[(n)-->(m) | m]",
		"COUNT { (n)-->() }", "EXISTS { (n)-->() }", "count(*)", "max(n.k)", "collect(n)", "1 + count(*)",
	}
	clauses := []string{
		"MATCH (n) RETURN # AS v ORDER BY @",
		"MATCH (n) RETURN DISTINCT # AS v ORDER BY @",
		"MATCH (n) RETURN #, # AS v ORDER BY @ LIMIT 1",
		"MATCH (n) WITH # AS v ORDER BY @ RETURN v",
		"MATCH (n) WITH # AS v WHERE @ > 0 RETURN v",
		"MATCH (n) WITH # AS v RETURN @ AS c",
		"MATCH (n) CALL { WITH n RETURN # AS v } RETURN v ORDER BY @",
		"MATCH (n) CALL { WITH n RETURN # AS v } RETURN @ AS c",
		"MATCH (n) WITH # AS w UNWIND [w] AS v RETURN @ AS c",
	}
	uses := []string{"COUNT { MATCH (v) }", "COUNT { (v)-->() }", "size([(v)-->() | 1])", "COUNT { MATCH ()-[v]->() }"}
	for _, clause := range clauses {
		t.Run(clause, func(t *testing.T) {
			t.Parallel()
			for _, e := range exprs {
				for _, use := range uses {
					stmt := strings.NewReplacer("#", e, "@", use).Replace(clause)
					if got, err := namedRows(eng, stmt, false); err == nil || !strings.Contains(err.Error(), "VariableTypeConflict") {
						t.Errorf("%s\n got %s, error %v\nwant VariableTypeConflict", stmt, got, err)
					}
				}
			}
		})
	}
}

// TestUnknownValueAsEntity_3896 covers a value whose kind is known at run time only: a
// pattern refuses a number and takes a node, in a sort key as elsewhere.
func TestUnknownValueAsEntity_3896(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, clause := range []string{
		"MATCH (n:A) WITH {a: #} AS m RETURN m.a AS v ORDER BY @",
		"MATCH (n:A) WITH {a: #} AS m RETURN m.a AS v ORDER BY @ LIMIT 1",
		"MATCH (n:A) WITH {a: #} AS m RETURN DISTINCT m.a AS v ORDER BY @",
		"MATCH (n:A) WITH {a: #} AS m RETURN m.a AS v, count(*) AS c ORDER BY 1 + @",
		"MATCH (n:A) WITH {a: #} AS m WITH m.a AS v ORDER BY @ RETURN v",
		"MATCH (n:A) WITH {a: #} AS m WITH m.a AS v WHERE @ >= 0 RETURN v",
		"MATCH (n:A) WITH {a: #} AS m CALL { WITH m RETURN m.a AS v } RETURN v ORDER BY @",
		"MATCH (n:A) WITH [#] AS l UNWIND l AS v RETURN v ORDER BY @",
		"MATCH (n:A) WITH {a: #} AS m UNWIND [0, 1] AS i WITH m.a AS v, i ORDER BY @, i RETURN v LIMIT 1",
	} {
		t.Run(clause, func(t *testing.T) {
			t.Parallel()
			for _, use := range []string{"COUNT { MATCH (v) }", "COUNT { (v)-->() }", "size([(v)-->() | 1])", "COUNT { WITH 1 AS o MATCH (v)-->() RETURN 1 AS z }"} {
				for value, want := range map[string]string{"n": namesA, "n.k": "", "null": "null"} {
					stmt := strings.NewReplacer("#", value, "@", use).Replace(clause)
					got, err := namedRows(eng, stmt, false)
					if value == "n" || value == "null" {
						if err != nil || !strings.HasPrefix(got, want) {
							t.Errorf("%s\n got %s, error %v\nwant %s", stmt, got, err, want)
						}
					} else if err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
						t.Errorf("%s\n got %s, error %v\nwant InvalidArgumentType", stmt, got, err)
					}
				}
			}
		})
	}
}

// TestValueThatIsNoReference_3896 pins what only looks like a value used as an entity, and
// the functions that do give one.
func TestValueThatIsNoReference_3896(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, c := range [][2]string{
		{"MATCH (n:A) RETURN n.k AS v ORDER BY size([v IN [n] | COUNT { (v)-->() }])", "Integer 1"},
		{"MATCH (n) RETURN n.k AS v ORDER BY [v IN [n] | COUNT { (v)-[:R]->() }]", "Integer 2 ; Integer 1"},
		{"MATCH (n) RETURN DISTINCT n AS v ORDER BY [v IN [1] | v], [n IN [v] | COUNT { (n)-[:R]->() }]", namesB + " ; " + namesA},
		{"MATCH (n) WITH n.k AS q WHERE any(n IN [1] WHERE n = 1 AND q = 1) RETURN q", "Integer 1"},
		{"MATCH (n:A), (o:B) WITH n.k AS q, o WHERE any(n IN [o] WHERE q = 1 AND COUNT { (n)-[:S]->() } = 1) RETURN q", "Integer 1"},
		{"MATCH (n:A), (o:B) WITH n.k AS q, o WHERE any(n IN [o] WHERE q = 1 AND COUNT { (n)-[:R]->() } = 1) RETURN count(q)", "Integer 0"},
		{"MATCH (n:A) RETURN 1 AS v ORDER BY COUNT { CALL { MATCH (v) RETURN 1 AS o } RETURN o }", "Integer 1"},
		{"MATCH ()-[r:R]->() WITH startNode(r) AS v RETURN v ORDER BY COUNT { (v)-->() }", namesA},
		{"MATCH (n) WITH coalesce(null, n) AS v MATCH (v)-[:R]->() RETURN v.k", "Integer 1"},
		{"MATCH (n:A) WITH head(collect(n)) AS v MATCH (v)-->(m) RETURN m.k", "Integer 2"},
		{"MATCH (n) WITH CASE WHEN n.k = 1 THEN n END AS v MATCH (v)-->(m) RETURN m.k", "Integer 2"},
		{"MATCH (n:A) WITH {k: n} AS m WITH m.k AS v MATCH (v)-->(o) RETURN o.k", "Integer 2"},
		{"MATCH ()-[r:R]->() WITH [r] AS rs MATCH ()-[rs*]->(m) RETURN m.k", "Integer 2"},
		{"MATCH (:A)-[rs*1..1]->() WITH rs[0..1] AS q MATCH ()-[q*]->(m) RETURN m.k", "Integer 2"},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			checkShapes(t, eng, c[0], c[1])
		})
	}
}
