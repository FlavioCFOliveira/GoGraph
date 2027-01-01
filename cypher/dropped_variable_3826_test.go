package cypher_test

// dropped_variable_3826_test.go — rmp #3826: a variable that WITH does not project
// is out of scope, so a later clause that names it binds a new variable. The
// translator took it for the old one, whose column is gone, and the clause matched
// or created nothing.
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// droppedGraph has two nodes and one relationship each way.
const droppedGraph = "CREATE (a:A {k: 1})-[:R]->(b:B {k: 2}), (b)-[:S]->(a)"

func TestDroppedVariableIsNewVariable_3826(t *testing.T) {
	testfw.Begin(t).Parallel()
	cases := []struct {
		name, setup, query string // # is the reused name; setup runs before query
		want               string // the one value the query returns
	}{
		{"match", "", "MATCH (b) WITH 1 AS x MATCH (#) RETURN count(*)", "4"},
		{"match after optional", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (c:None) MATCH (#) RETURN count(*)", "4"},
		{"optional", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (#) RETURN count(#)", "4"},
		{"optional, end of a path", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (a)-[r:R]->(#) RETURN count(#)", "2"},
		{"optional, second path", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (a:A), (#) RETURN count(#)", "4"},
		{"optional, property map", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (#), (c {k: #.k}) RETURN count(c)", "4"},
		{"optional, relationship", "", "MATCH ()-[b]->() WITH 1 AS x OPTIONAL MATCH ()-[#]->() RETURN count(#)", "4"},
		{"optional, variable-length relationship", "", "MATCH ()-[b*1..1]->() WITH 1 AS x OPTIONAL MATCH ()-[#*1..1]->() RETURN count(#)", "4"},
		{"optional, path", "", "MATCH b = ()-->() WITH 1 AS x OPTIONAL MATCH # = ()-->() RETURN count(#)", "4"},
		{"optional, shortest path", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH p = shortestPath((a:A)-[*]->(#:B)) RETURN count(p)", "2"},
		{"relationship after optional", "", "MATCH ()-[b]->() WITH 1 AS x OPTIONAL MATCH (c:None) MATCH ()-[#]->() RETURN count(*)", "4"},
		{"optional over optional", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (c:None) OPTIONAL MATCH (#) RETURN count(#)", "4"},
		{"optional after aggregation", "", "MATCH (b) WITH count(b) AS x OPTIONAL MATCH (#) RETURN count(#)", "2"},
		{"star after optional", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (c:None) WITH * MATCH (#) RETURN count(*)", "4"},
		{"sort key, match", "", "MATCH (b) WITH b.k AS x ORDER BY b.k MATCH (#) RETURN sum(#.k)", "6"},
		{"sort key, optional", "", "MATCH (b) WITH b.k AS x ORDER BY b.k OPTIONAL MATCH (#) RETURN sum(#.k)", "6"},
		{"sort key, relationship", "", "MATCH ()-[b]->() WITH 1 AS x ORDER BY type(b) MATCH ()-[#]->() RETURN count(#)", "4"},
		{"sort key, exists", "", "MATCH (b) WITH b.k AS x ORDER BY b.k MATCH (a:A) WHERE EXISTS { MATCH (#:B) } RETURN count(*)", "2"},
		{"sort key, count", "", "MATCH (b) WITH b.k AS x ORDER BY b.k RETURN sum(COUNT { MATCH (#) })", "4"},
		{"sort key, count expression pattern", "", "MATCH (b) WITH b.k AS x ORDER BY b.k RETURN sum(COUNT { (#) })", "4"},
		{"sort key, comprehension", "", "MATCH (b), (a:A) WITH a, b.k AS x ORDER BY b.k RETURN sum(size([(a)-[:R]->(#) | 1]))", "2"},
		{"sort key, call", "", "MATCH (b) WITH b.k AS x ORDER BY b.k CALL { MATCH (#) RETURN count(*) AS n } RETURN sum(n)", "4"},
		{"sort key, create", "MATCH (b) WITH b.k AS x ORDER BY b.k CREATE (#)", "MATCH (n) RETURN count(n)", "4"},
		{"sort key, unwind", "", "MATCH (b) WITH b.k AS x ORDER BY b.k UNWIND [1, 2] AS # RETURN sum(#)", "6"},
		{"call", "", "MATCH (b) WITH 1 AS x CALL { MATCH (#) RETURN count(*) AS n } RETURN sum(n)", "4"},
		{"call, imported", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (c:None) CALL { WITH x MATCH (#) RETURN count(*) AS n } RETURN sum(n)", "4"},
		{"call, dropped inside", "", "MATCH (b) CALL { WITH b WITH 1 AS x OPTIONAL MATCH (#) RETURN count(#) AS n } RETURN sum(n)", "4"},
		{"call, returned", "", "MATCH (b) WITH 1 AS x CALL { MATCH (#:A) RETURN # } RETURN sum(#.k)", "2"},
		{"exists", "", "MATCH (b:B) WITH 1 AS x MATCH (a:A) WHERE EXISTS { MATCH (a)-[:R]->(#) } RETURN count(*)", "1"},
		{"exists, optional inside", "", "MATCH (a:B) WHERE EXISTS { MATCH (b:A) WITH 1 AS x OPTIONAL MATCH (#:B) WITH # WHERE #.k = 2 RETURN # } RETURN count(*)", "1"},
		{"exists after optional", "", "MATCH (b:A) WITH 1 AS x OPTIONAL MATCH (a:A) WHERE EXISTS { MATCH (a)-[:R]->(#) } RETURN count(a)", "1"},
		{"count", "", "MATCH (b) WITH 1 AS x RETURN sum(COUNT { MATCH (#) })", "4"},
		{"comprehension", "", "MATCH (a:A), (b) WITH a RETURN sum(size([(a)-[:R]->(#) | 1]))", "2"},
		{"comprehension, relationship", "", "MATCH (a:A), ()-[b]->() WITH a RETURN sum(size([(a)-[#:R]->() | 1]))", "2"},
		{"create", "MATCH (b) WITH 1 AS x CREATE (#)", "MATCH (n) RETURN count(n)", "4"},
		{"create, relationship", "MATCH (b) WITH 1 AS x CREATE (#:M)-[:T]->(:N)", "MATCH ()-[r:T]->(:N) RETURN count(r)", "2"},
		{"create, named relationship", "MATCH ()-[b]->() WITH 1 AS x CREATE (:M)-[#:T]->(:N)", "MATCH ()-[r:T]->() RETURN count(r)", "2"},
		{"create twice", "MATCH (b) CREATE (:N) WITH 1 AS x CREATE (#:N)", "MATCH (n:N) RETURN count(n)", "4"},
		{"merge", "MATCH (b) WITH 1 AS x MERGE (#:N {k: x})", "MATCH (n:N) RETURN count(n)", "1"},
		{"merge, bound source", "MATCH (a:A), (b:B) WITH a MERGE (a)-[:T]->(#)", "MATCH (:A)-[:T]->(n) RETURN count(n)", "1"},
		{"merge, does not reuse the dropped node", "MATCH (a:A), (b:B) WITH a MERGE (a)-[:T]->(#)", "MATCH (n) RETURN count(n)", "3"},
		{"merge, chain", "MATCH (a:A), (b:B) WITH a MERGE (a)-[:T]->(#)-[:U]->(d)", "MATCH (n) RETURN count(n)", "4"},
		{"foreach, create", "MATCH (b) WITH 1 AS x FOREACH (i IN [1] | CREATE (#))", "MATCH (n) RETURN count(n)", "4"},
		{"foreach, merge", "MATCH (a:A), (b:B) WITH a FOREACH (i IN [1] | MERGE (a)-[:T]->(#))", "MATCH (n) RETURN count(n)", "3"},
		{"clause isolation, match after create", "", "UNWIND [1, 2] AS i CREATE (b:N) WITH i MATCH (#:N) RETURN count(*)", "4"},
		{"clause isolation, optional after create", "", "UNWIND [1, 2] AS i CREATE (b:N) WITH i OPTIONAL MATCH (#:N) RETURN count(#)", "4"},
		{"clause isolation, create after match", "MATCH (b), (c) WITH 1 AS x CREATE (#)", "MATCH (n) RETURN count(n)", "6"},
		{"clause isolation, merge after create", "UNWIND [1, 2] AS i CREATE (b:N {k: i}) WITH i MERGE (#:N {k: 2})", "MATCH (n:N) RETURN count(n)", "2"},
		{"union", "", "MATCH (b) WITH 1 AS x OPTIONAL MATCH (#) RETURN count(#) AS n UNION MATCH (b) WITH 1 AS x MATCH (#) RETURN count(*) AS n", "4"},
		{"control: kept, match", "", "MATCH (b) OPTIONAL MATCH (c:None) MATCH (b) RETURN count(*)", "2"},
		{"control: kept through WITH", "", "MATCH (b) WITH b OPTIONAL MATCH (b)-[r:R]->(c) MATCH (b) RETURN count(*)", "2"},
		{"control: sort key, kept relationship", "", "MATCH (b)-[r]->() WITH r ORDER BY b.k MATCH ()-[r]->(c) RETURN sum(c.k)", "3"},
		{"control: sort key, kept list of relationships", "", "MATCH (b)-[r*1..1]->() WITH r ORDER BY b.k RETURN sum(size(r))", "2"},
		{"control: sort key, kept path", "", "MATCH p = (b)-->() WITH p ORDER BY b.k RETURN sum(length(p))", "2"},
		{"control: sort key, renamed node", "", "MATCH (b) WITH b AS c ORDER BY b.k DESC MATCH (c)-[:R]->(d) RETURN sum(c.k * 10 + d.k)", "12"},
		{"control: sort key, order kept", "", "MATCH (b) WITH b.k AS x ORDER BY b.k DESC RETURN collect(x)", "[2, 1]"},
		{"control: kept path, optional", "", "MATCH p = (:A)-->(:B) OPTIONAL MATCH (c {k: length(p)}) RETURN count(c)", "1"},
		{"control: kept path, match", "", "MATCH p = (:A)-->(:B) MATCH (c {k: length(p)}) RETURN count(c)", "1"},
		{"control: kept path, create between", "", "MATCH p = (:A)-->(:B) CREATE (:N) WITH * OPTIONAL MATCH (c:A {k: length(p)}) RETURN count(c)", "1"},
	}
	for _, c := range cases {
		// A new name must give the same result as the reused one.
		for _, name := range []string{"b", "fresh"} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				eng := newEngine3040(t)
				mustRun3040(t, eng, droppedGraph)
				if c.setup != "" {
					mustRun3040(t, eng, strings.ReplaceAll(c.setup, "#", name))
				}
				q := strings.ReplaceAll(c.query, "#", name)
				cols, rows := mustRun3040(t, eng, q)
				if len(rows) != 1 || len(cols) != 1 {
					t.Fatalf("%s: %d rows of %v, want one value", q, len(rows), cols)
				}
				if got := rows[0][cols[0]].String(); got != c.want {
					t.Errorf("%s = %s, want %s", q, got, c.want)
				}
			})
		}
	}
}
