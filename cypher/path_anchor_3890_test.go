package cypher

// path_anchor_3890_test.go — paths walked from their bound node (rmp #3890): the rows
// are those of the written order, and the cost does not grow with the graph.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPathAnchor_RowsOfWrittenOrder compares each statement with the same one whose
// path is named, which keeps the order it is written in, over random multigraphs with
// loops and parallel relationships.
func TestPathAnchor_RowsOfWrittenOrder(t *testing.T) {
	env := testfw.Begin(t)
	rnd := env.Rand()
	const from = `MATCH (b:L) `
	const row = ` RETURN b.i, x.i, y.i`
	statements := []struct{ name, query string }{
		{"last node", from + `OPTIONAL MATCH @(x)-[:A]->(y)<-[:B]-(b)` + row},
		{"middle node", from + `OPTIONAL MATCH @(x)-[:A]->(b)-[:B]->(y)` + row},
		{"middle node, one type", from + `OPTIONAL MATCH @(x)-[:A]-(b)-[:A]-(y)` + row},
		{"middle node with label and map", from + `OPTIONAL MATCH @(x)-->(b:M {k: 1})-->(y)` + row},
		{"relationships", from + `OPTIONAL MATCH @(x)-[r]->(y)-[s]->(b) RETURN b.i, r.i, s.i, startNode(r).i, endNode(s).i`},
		{"relationship map", from + `OPTIONAL MATCH @(x)-[{k: 1}]->(y)-[r {k: b.k}]->(b)` + row},
		{"loop", from + `OPTIONAL MATCH @(x)-->(b)-->(x)-->(y)` + row},
		{"anonymous nodes", from + `OPTIONAL MATCH @(:M)-->()-[r]->(b) RETURN b.i, r.i`},
		{"variable length", from + `OPTIONAL MATCH @(x)-[:A*1..2]->(y)-[*0..1]->(b)` + row},
		{"variable length with map", from + `OPTIONAL MATCH @(x)-[:A*1..2 {k: 1}]->(b)-->(y)` + row},
		{"map over a later node", from + `OPTIONAL MATCH @(x {k: y.k})-->(y {k: b.k})-->(b)` + row},
		{"where", from + `OPTIONAL MATCH @(x)-->(y)-->(b) WHERE x.k < y.k OR b.k = 1` + row},
		{"constant key", from + `OPTIONAL MATCH @(x {k: 1})-->(y)-->(b)` + row},
		{"two bound nodes", `MATCH (b:L)-->(c) OPTIONAL MATCH @(x)-->(c)<--(y)-->(b) RETURN b.i, c.i, x.i, y.i`},
		{"bound relationship", `MATCH (b:L)<-[r]-() OPTIONAL MATCH @(x)-->(y)-[r]->(b) RETURN b.i, r.i, x.i, y.i`},
		{"null node", `MATCH (a:L) OPTIONAL MATCH (a)-[:B]->(b) OPTIONAL MATCH @(x)-->(y)-->(b) RETURN a.i, b.i, x.i, y.i`},
		{"after a path", from + `OPTIONAL MATCH (b)-->(y), @(x)-->(y)` + row},
		{"before a path", from + `OPTIONAL MATCH @(x)-->(b), (x)-->(y)` + row},
		{"exists pattern", `MATCH (b) WHERE EXISTS { @(:M)-[:A]->()-[:B]->(b) } RETURN b.i`},
		{"exists body", `MATCH (b) WHERE EXISTS { MATCH (b)-[:A]->(y) MATCH @(x:M)-[:B]->(y) WHERE x.k <> b.k } RETURN b.i`},
		{"not exists", `MATCH (b) WHERE NOT EXISTS { @(x)-->(b)-->(x) } RETURN b.i`},
		{"count", `MATCH (b) RETURN b.i, COUNT { @(x)-->(y:M)-->(b) } AS n`},
		{"count of a body", `MATCH (b) RETURN b.i, COUNT { MATCH @(x)-->(b)-->(y) WHERE x.k = y.k } AS n`},
		{"comprehension", `MATCH (b) UNWIND [@(x)-[:A]->(y)-->(b) WHERE x.k > 0 | x.i * 100 + y.i] AS v RETURN b.i, v`},
		{"call", from + `CALL { WITH b MATCH @(x)-->(y)-->(b) RETURN x, y }` + row},
	}
	rows := make([]int, len(statements))
	for round := range 6 {
		e := NewEngine(lpgtest.StringFloat64(t))
		nodes := 6 + rnd.IntN(5)
		for i := range nodes {
			label := []string{":L", ":M", ":L:M", ""}[rnd.IntN(4)]
			runWrite(t, e, fmt.Sprintf(`CREATE (%s {i: %d, k: %d})`, label, i, rnd.IntN(3)))
		}
		for i := range 2 * nodes {
			runWrite(t, e, fmt.Sprintf(`MATCH (a {i: %d}), (b {i: %d}) CREATE (a)-[:%s {i: %d, k: %d}]->(b)`,
				rnd.IntN(nodes), rnd.IntN(nodes), []string{"A", "B"}[rnd.IntN(2)], i, rnd.IntN(2)))
		}
		for i, s := range statements {
			got := sortedRows(t, e, strings.Replace(s.query, "@", "", 1))
			want := sortedRows(t, e, strings.Replace(s.query, "@", "zz = ", 1))
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("round %d, %s: %s\n got %v\nwant %v", round, s.name, s.query, got, want)
			}
			rows[i] += len(want)
		}
	}
	for i, s := range statements {
		if rows[i] == 0 {
			t.Errorf("%s returned no row in any round: the comparison proves nothing", s.name)
		}
	}
}

// TestPathAnchor_CostIndependentOfGraph checks the shape of LDBC ic5: the accesses of
// a pattern that ends at a bound node do not grow with nodes unrelated to it.
func TestPathAnchor_CostIndependentOfGraph(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `UNWIND range(1, 4) AS f CREATE (g:Forum {i: f}) WITH g UNWIND range(1, 3) AS p CREATE (g)-[:HOLDS]->(:Post {i: p})-[:BY]->(:Person {i: p})`)
	hitsRe := regexp.MustCompile(`dbhits=(\d+)`)
	hits := func(q string) (n int) {
		t.Helper()
		plan, err := e.Profile(context.Background(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range hitsRe.FindAllStringSubmatch(plan, -1) {
			h, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatal(err)
			}
			n += h
		}
		return n
	}
	queries := []string{
		`MATCH (f:Forum) OPTIONAL MATCH (x)<-[:BY]-(p)<-[:HOLDS]-(f) WHERE x.i > 1 RETURN f.i, count(p) AS n`,
		`MATCH (f:Forum) WHERE EXISTS { (x)<-[:BY]-(p)<-[:HOLDS]-(f) } RETURN f.i`,
	}
	before := make([]int, len(queries))
	for i, q := range queries {
		before[i] = hits(q)
	}
	runWrite(t, e, `UNWIND range(1, 500) AS i CREATE (:Other {i: i})<-[:BY]-(:Other {i: -i})`)
	for i, q := range queries {
		if after := hits(q); before[i] == 0 || after != before[i] {
			t.Errorf("%d accesses, and %d with 1000 unrelated nodes more: %s", before[i], after, q)
		}
	}
}
