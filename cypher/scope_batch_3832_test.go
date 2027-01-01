package cypher_test

// scope_batch_3832_test.go — what a name means to a clause (rmp #3832 to #3838).
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// scopeCase is a statement over [droppedGraph] and the one value it returns, or a
// part of the error it raises.
type scopeCase struct{ query, want, err string }

func checkScopeCases(t *testing.T, cases []scopeCase) {
	t.Helper()
	checkCasesOn(t, droppedGraph, cases)
}

// checkCasesOn is [checkScopeCases] over the graph the statement graph creates. Each
// case is a parallel subtest over a graph of its own.
func checkCasesOn(t *testing.T, graph string, cases []scopeCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			t.Parallel()
			eng := newEngine3040(t)
			mustRun3040(t, eng, graph)
			cols, rows, err := run3040(t, eng, c.query)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got rows %v, error %v; want error %s", rows, err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || len(cols) != 1 {
				t.Fatalf("%d rows of %v, want one value", len(rows), cols)
			}
			if got := rows[0][cols[0]].String(); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestVariableLengthPathInScope_3832(t *testing.T) {
	testfw.Begin(t).Parallel()
	const p = "MATCH p = (:A)-[*1..1]->(:B) "
	checkScopeCases(t, []scopeCase{
		{query: p + "WITH * RETURN length(p)", want: "1"},
		{query: p + "WITH *, 1 AS y RETURN length(p)", want: "1"},
		{query: p + "RETURN *", want: "<(node#1)-[rel#1:R]->(node#2)>"},
		{query: p + "MATCH (c {k: length(p)}) RETURN count(c)", want: "1"},
		{query: p + "OPTIONAL MATCH (c {k: length(p)}) RETURN count(c)", want: "1"},
		{query: p + "WHERE EXISTS { MATCH (c {k: length(p)}) } RETURN count(*)", want: "1"},
		{query: p + "CREATE (:N) WITH * RETURN length(p)", want: "1"},
		// A path the WITH dropped is a new variable.
		{query: "MATCH p = ()-[*1..1]->() WITH 1 AS x OPTIONAL MATCH p = (:A)-[*1..1]->() RETURN count(p)", want: "2"},
	})
}

func TestPathInWriteExpressions_3833(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		fixed = "MATCH p = (a:A)-->(b:B) "
		star  = "MATCH p = (a:A)-[r*1..1]->(b:B) "
	)
	cases := make([]scopeCase, 0, 31)
	for _, m := range []string{fixed, star} {
		cases = append(cases,
			scopeCase{query: m + "CREATE (d:N {k: length(p)}) RETURN d.k", want: "1"},
			scopeCase{query: m + "CREATE (d:N {k: [n IN nodes(p) | n.k]}) RETURN d.k", want: "[1, 2]"},
			scopeCase{query: m + "CREATE (a)-[t:T {k: length(p)}]->(b) RETURN t.k", want: "1"},
			scopeCase{query: m + "MERGE (d:N {k: length(p)}) RETURN d.k", want: "1"},
			scopeCase{query: m + "MERGE (d:N {z: 1}) ON CREATE SET d.k = length(p) RETURN d.k", want: "1"},
			scopeCase{query: m + "MERGE (a)-[t:T {k: length(p)}]->(b) RETURN t.k", want: "1"},
			scopeCase{query: m + "MERGE (a)-[t:T {k: length(p)}]->(d:N {k: length(p)}) RETURN t.k + d.k", want: "2"},
			scopeCase{query: m + "SET a.k = length(p) + 5 RETURN a.k", want: "6"},
			scopeCase{query: m + "SET a += {k: length(p) + 5} RETURN a.k", want: "6"},
			scopeCase{query: m + "FOREACH (i IN [1] | CREATE (:N {k: length(p)})) WITH 1 AS x MATCH (n:N) RETURN n.k", want: "1"},
			scopeCase{query: m + "WITH p, 1 AS y MATCH (q) CREATE (d:N {k: length(p)}) RETURN sum(d.k)", want: "2"},
			scopeCase{query: m + "CREATE (d:N {k: p}) RETURN d.k", err: "InvalidPropertyType"},
		)
	}
	checkScopeCases(t, append(cases,
		scopeCase{query: star + "CREATE (d:N {k: size(r)}) RETURN d.k", want: "1"},
		scopeCase{query: star + "WITH r CREATE (d:N {k: size(r)}) RETURN d.k", want: "1"},
		scopeCase{query: star + "SET a += {k: type(r[0])} RETURN a.k", want: `"R"`},
		scopeCase{query: "MATCH p = shortestPath((a:A)-[*]->(b:B)) CREATE (d:N {k: length(p)}) RETURN d.k", want: "1"},
		scopeCase{query: "CREATE p = (:N)-[:T]->(:N) CREATE (d:M {k: length(p)}) RETURN d.k", want: "1"},
		scopeCase{query: "MATCH (a:A) OPTIONAL MATCH p = (a)-[:None]->() CREATE (d:N {k: length(p)}) RETURN d.k", want: "null"},
		scopeCase{query: "MATCH (a:A) OPTIONAL MATCH p = (a)-[:None*]->() CREATE (d:N {k: length(p)}) RETURN d.k", want: "null"},
	))
}

func TestNullMatchesNothing_3834(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		node = "OPTIONAL MATCH (a:None) "
		rel  = "OPTIONAL MATCH ()-[r:None]->() "
	)
	checkScopeCases(t, []scopeCase{
		{query: rel + "MATCH ()-[r]->() RETURN count(*)", want: "0"},
		{query: rel + "MATCH ()<-[r]-() RETURN count(*)", want: "0"},
		{query: rel + "MATCH ()-[r]-() RETURN count(*)", want: "0"},
		{query: rel + "MATCH (x)-[r]->(y) RETURN count(*)", want: "0"},
		{query: rel + "MATCH ()-[r]->(), (c) RETURN count(*)", want: "0"},
		{query: rel + "MATCH ()-[r*1..1]->() RETURN count(*)", want: "0"},
		{query: rel + "OPTIONAL MATCH ()-[r]->(), (c:A) RETURN count(c)", want: "0"},
		{query: rel + "RETURN size([()-[r]->() | 1])", want: "0"},
		{query: rel + "RETURN COUNT { ()-[r]->() }", want: "0"},
		{query: rel + "WITH r WHERE ()-[r]->() RETURN count(*)", want: "0"},
		{query: "WITH null AS r MATCH ()-[r]->() RETURN count(*)", want: "0"},
		{query: "WITH null AS r MATCH ()-[r*]->() RETURN count(*)", want: "0"},
		{query: "OPTIONAL MATCH ()-[r:None*1..1]->() MATCH ()-[r*1..1]->() RETURN count(*)", want: "0"},
		{query: node + "MATCH (a) RETURN count(*)", want: "0"},
		{query: node + "MATCH (c), (a) RETURN count(*)", want: "0"},
		{query: node + "MATCH p = (a) RETURN count(*)", want: "0"},
		{query: node + "MATCH (a)-->() RETURN count(*)", want: "0"},
		{query: node + "MATCH ()-->(a) RETURN count(*)", want: "0"},
		{query: node + "MATCH (a)-[*0..1]->() RETURN count(*)", want: "0"},
		{query: node + "MATCH ()-[*0..1]->(a) RETURN count(*)", want: "0"},
		{query: node + "OPTIONAL MATCH (a) RETURN count(*)", want: "1"},
		{query: node + "OPTIONAL MATCH (a), (c:A) RETURN count(c)", want: "0"},
		{query: node + "RETURN COUNT { (a) }", want: "0"},
		{query: node + "RETURN EXISTS { MATCH (a) }", want: "false"},
		{query: node + "WITH a WHERE EXISTS { MATCH (a) } RETURN count(*)", want: "0"},
		{query: node + "CALL { WITH a MATCH (a) RETURN count(*) AS n } RETURN n", want: "0"},
		// What is not null still matches (Match2 [6], [7] rename the relationship).
		{query: "MATCH ()-[r1]->(:B) WITH r1 AS r2 MATCH ()-[r2]->() RETURN type(r2)", want: `"R"`},
		{query: "MATCH ()-[r1]->(:B) WITH r1 AS r2, count(*) AS c MATCH ()-[r2]->() RETURN type(r2)", want: `"R"`},
		{query: "MATCH ()-[r]->() MATCH ()-[r]->() RETURN count(r)", want: "2"},
		{query: "MATCH (a) MATCH (a) RETURN sum(a.k)", want: "3"},
		{query: "MATCH (a) MATCH p = (a) RETURN sum(length(p) + a.k)", want: "3"},
	})
}

func TestWithWhereSubqueryReadsBothScopes_3835(t *testing.T) {
	testfw.Begin(t).Parallel()
	const a = "MATCH (a:A) WITH a.k AS k WHERE "
	checkScopeCases(t, []scopeCase{
		{query: a + "EXISTS { MATCH (a) WHERE a.k = k + 1 } RETURN count(*)", want: "0"},
		{query: a + "EXISTS { MATCH (a) WHERE a.k = k } RETURN count(*)", want: "1"},
		{query: a + "NOT EXISTS { MATCH (a) WHERE a.k = k + 1 } RETURN count(*)", want: "1"},
		{query: a + "EXISTS { (a)-->(c) WHERE c.k = k } RETURN count(*)", want: "0"},
		{query: a + "COUNT { MATCH (a) WHERE a.k = k + 1 } > 0 RETURN count(*)", want: "0"},
		{query: a + "size([(a)-->(c) WHERE c.k = k | 1]) = 0 RETURN count(*)", want: "1"},
		{query: "MATCH (b:B) WITH b.k AS k WHERE (b)-[:R]->({k: k}) RETURN count(*)", want: "0"},
		{query: "MATCH (a) WITH a.k AS k ORDER BY a.k DESC WHERE EXISTS { MATCH (a) WHERE a.k = k } RETURN collect(k)", want: "[2, 1]"},
		{query: "MATCH (a), (c) WITH DISTINCT 1 AS k WHERE EXISTS { MATCH (a) WHERE a.k >= k } RETURN count(*)", want: "1"},
		{query: "MATCH p = (:A)-->(:B) WITH 1 AS k WHERE EXISTS { MATCH (c {k: length(p)}) WHERE c.k = k } RETURN count(*)", want: "1"},
		{query: "MATCH p = (:A)-[*1..1]->(:B) WITH 1 AS k WHERE EXISTS { MATCH (c {k: length(p)}) WHERE c.k = k } RETURN count(*)", want: "1"},
		// The variable leaves the scope after the WHERE.
		{query: a + "EXISTS { MATCH (a) WHERE a.k = k } MATCH (a) RETURN count(*)", want: "2"},
		{query: a + "EXISTS { MATCH (a) WHERE a.k = k } RETURN *", want: "1"},
	})
}

func TestAliasKindInItsClause_3836(t *testing.T) {
	testfw.Begin(t).Parallel()
	const conflict = "VariableTypeConflict"
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (n) WITH n AS m WHERE ()-[m]->() RETURN count(*)", err: conflict},
		{query: "MATCH ()-[r]->() WITH r AS m WHERE (m)-->() RETURN count(*)", err: conflict},
		{query: "MATCH (n) RETURN n AS m ORDER BY size([()-[m]->() | 1])", err: conflict},
		// The alias hides the variable of the same name.
		{query: "MATCH (n)-[r:R]->() WITH r AS n WHERE ()-[n]->() RETURN type(n)", want: `"R"`},
		{query: "MATCH (n)-[r:R]->() RETURN r AS n ORDER BY size([()-[n]->() | 1])", want: "-[rel#1:R]->"},
		{query: "MATCH (n:A) WITH n AS m WHERE (m)-->() RETURN m.k", want: "1"},
	})
}

func TestYieldHasType_3837(t *testing.T) {
	testfw.Begin(t).Parallel()
	const conflict = "VariableTypeConflict"
	checkScopeCases(t, []scopeCase{
		{query: "CALL db.labels() YIELD label MATCH (label) RETURN count(*)", err: conflict},
		{query: "CALL db.labels() YIELD label AS l WITH l MATCH ()-[l]->() RETURN count(*)", err: conflict},
		{query: "CALL { CALL db.labels() YIELD label RETURN label } MATCH (label) RETURN 1", err: conflict},
		{query: "MATCH (a) WHERE EXISTS { CALL db.labels() YIELD label MATCH (label) RETURN 1 } RETURN 1", err: conflict},
		{query: "CALL db.labels() YIELD label WHERE label = 'A' RETURN label", want: `"A"`},
		{query: "CALL no.such() YIELD x MATCH (x) RETURN 1", err: "procedure not found"},
	})
}

func TestItemsAfterStar_3838(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "CALL { MATCH (n:A) RETURN *, 1 AS y } RETURN y", want: "1"},
		{query: "CALL { MATCH (n:A) RETURN *, 1 AS y UNION MATCH (n:B) RETURN *, 2 AS y } RETURN sum(n.k * 10 + y)", want: "33"},
		{query: "MATCH (n:A) WITH *, 1 AS y RETURN n.k + y", want: "2"},
		{query: "MATCH (n) WITH *, n.k AS y ORDER BY y DESC RETURN collect(y)", want: "[2, 1]"},
		{query: "MATCH (n) WITH *, n.k AS y WHERE y = 2 RETURN n.k", want: "2"},
		{query: "MATCH (n) WITH *, count(*) AS c RETURN sum(c)", want: "2"},
		{query: "MATCH (n:A) WITH *, [(n)-->(m) | m.k] AS y RETURN y", want: "[2]"},
		{query: "WITH *, 1 AS y RETURN y", want: "1"},
		{query: "RETURN *, 1 AS y", want: "1"},
		{query: "MATCH (n) WHERE EXISTS { MATCH (n)-->(m) WITH *, 2 AS y WHERE m.k = y RETURN m } RETURN n.k", want: "1"},
		{query: "MATCH (n) WITH *, n.k + count(*) AS c RETURN sum(c)", want: "5"},
		{query: "MATCH (n:A) WITH *, 1 AS y, n AS m WHERE y = 1 AND (m)-->() RETURN m.k", want: "1"},
		{query: "MATCH (n) WITH *, n.k RETURN 1", err: "NoExpressionAlias"},
		{query: "MATCH (n) WITH *, n AS m WHERE ()-[m]->() RETURN 1", err: "VariableTypeConflict"},
		{query: "MATCH (n) WITH *, 1 AS y, 2 AS y RETURN y", err: "ColumnNameConflict"},
		{query: "MATCH (n) WITH *, z AS y RETURN y", err: "UndefinedVariable"},
		{query: "MATCH (n) RETURN *, z AS y", err: "UndefinedVariable"},
		{query: "MATCH (n) RETURN *, 1 AS n", err: "ColumnNameConflict"},
		{query: "MATCH (n) WITH *, 1 AS n RETURN n", err: "ColumnNameConflict"},
		{query: "MATCH (n) RETURN *, 1 AS y UNION RETURN 1 AS y", err: "DifferentColumnsInUnion"},
	})

	eng := newEngine3040(t)
	mustRun3040(t, eng, droppedGraph)
	cols, rows := mustRun3040(t, eng, "MATCH (n) RETURN *, n.k AS y ORDER BY y DESC LIMIT 1")
	if want := []string{"n", "y"}; !equalCols3040(cols, want) || len(rows) != 1 || rows[0]["y"].String() != "2" {
		t.Errorf("RETURN *, n.k AS y: columns %v, rows %v; want %v and y = 2", cols, rows, want)
	}
}
