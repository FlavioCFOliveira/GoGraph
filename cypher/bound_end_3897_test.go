package cypher

// bound_end_3897_test.go — a pattern whose last node alone is bound is walked from that
// node (rmp #3897): a hop of a MATCH, by cost, and a named path in a plan that runs once
// for each row. The rows are those of the written order.
//
// Layer: short.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReversedNamedPath_ListsTheWrittenOrder compares the elements of a named path bound
// at its last node with those of the path a user writes from that node, turned round,
// over random multigraphs with loops, parallel relationships and unmatched rows.
func TestReversedNamedPath_ListsTheWrittenOrder(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	const (
		forth = `[n IN nodes(p) | n.i] AS n, [r IN relationships(p) | r.i] AS r, length(p) AS l`
		back  = `reverse([n IN nodes(p) | n.i]) AS n, reverse([r IN relationships(p) | r.i]) AS r, length(p) AS l`
	)
	statements := []struct{ name, from, path, mirror, tail string }{
		{"one hop", `MATCH (b:L) OPTIONAL MATCH `, `(x)-[:A]->(b)`, `(b)<-[:A]-(x)`, ``},
		{"two hops", `MATCH (b:L) OPTIONAL MATCH `, `(x)-[:A]->(y)<-[:B]-(b)`, `(b)-[:B]->(y)<-[:A]-(x)`, ``},
		{"three hops, undirected", `MATCH (b:L) OPTIONAL MATCH `, `(x)-[:A]-(y)-[:B]-()-[:A]-(b)`, `(b)-[:A]-()-[:B]-(y)-[:A]-(x)`, ``},
		{"node twice", `MATCH (b:L) OPTIONAL MATCH `, `(x)-->(y)-->(x)-->(b)`, `(b)<--(x)<--(y)<--(x)`, ``},
		{"labels and maps", `MATCH (b:L) OPTIONAL MATCH `, `(:M)-[{k: 1}]->(y {k: b.k})-->(b)`, `(b)<--(y {k: b.k})<-[{k: 1}]-(:M)`, ``},
		{"after a path of the clause", `MATCH (b:L) OPTIONAL MATCH (b)-->(c), `, `(x)-->(c)`, `(c)<--(x)`, ``},
		{"before a path of the clause", `MATCH (b:L) OPTIONAL MATCH `, `(x)-->(y)-->(b)`, `(b)<--(y)<--(x)`, `, (y)-->(z)`},
		{"where of the path", `MATCH (b:L) OPTIONAL MATCH `, `(x)-->(y)-->(b)`, `(b)<--(y)<--(x)`, ` WHERE length(p) = 2 AND size(nodes(p)) = 3 AND x.k <= y.k`},
		{"null node", `MATCH (a:L) OPTIONAL MATCH (a)-[:B]->(b) OPTIONAL MATCH `, `(x)-->(b)`, `(b)<--(x)`, ``},
		{"call", `MATCH (b:L) CALL { WITH b MATCH `, `(x)-->(y)-->(b)`, `(b)<--(y)<--(x)`, ` RETURN p }`},
		{"carried on", `MATCH (b:L) OPTIONAL MATCH `, `(x)-->(y)-->(b)`, `(b)<--(y)<--(x)`, ` WITH b, p, 1 AS one MATCH (b)`},
		{"name used again", `MATCH (b:L) OPTIONAL MATCH p = (:M)-->(b) WITH b, count(p) AS c OPTIONAL MATCH `, `(x)-[:B]->(b)`, `(b)<-[:B]-(x)`, ``},
	}
	rows := make([]int, len(statements))
	for round := range 6 {
		e := NewEngine(randomPathGraph(t, rnd.IntN))
		for i, s := range statements {
			q := s.from + "p = " + s.path + s.tail + " RETURN b.i AS b, " + forth
			mirror := s.from + "p = " + s.mirror + s.tail + " RETURN b.i AS b, " + back
			got, want := sortedRows(t, e, q), sortedRows(t, e, mirror)
			if !slices.Equal(got, want) {
				t.Errorf("round %d, %s: %s\n got %v\nwant %v", round, s.name, q, got, want)
			}
			rows[i] += len(want)
		}
	}
	for i, s := range statements {
		if rows[i] == 0 {
			t.Errorf("%s returned no row in any round: the comparison proves nothing", s.name)
		}
	}
	// Of two paths of a clause only the one that ends at the bound node is reversed.
	two := NewEngine(buildAnchorGraph(t, `CREATE (:M {i: 1})-[:A]->(:L {i: 2})-[:B]->(:M {i: 3})`))
	if got, want := drainRows(t, two, `MATCH (b:L) OPTIONAL MATCH p = (x)-->(b), q = (b)-->(y) RETURN [n IN nodes(p) | n.i] AS p, [n IN nodes(q) | n.i] AS q`),
		[]string{"p=[1, 2]|q=[2, 3]"}; !slices.Equal(got, want) {
		t.Errorf("two paths list %q, want %q", got, want)
	}
	// A path that a later clause writes under the name of a reversed one is not one.
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `CREATE (:L {i: 1})<-[:A]-(:M {i: 2})`)
	got := drainWrite(t, e, `MATCH (b:L) OPTIONAL MATCH p = (x)-->(b) WITH b, x CREATE p = (:N {i: 7})-[:C]->(:N {i: 8}) RETURN [n IN nodes(p) | n.i] AS n`)
	if want := []string{"[7, 8]"}; !slices.Equal(got, want) {
		t.Errorf("a created path lists %v, want %v", got, want)
	}
}

// drainWrite runs the writing statement q, which returns one column, and returns its rows.
func drainWrite(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	res, err := e.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for res.Next() {
		for _, v := range res.Record() {
			out = append(out, fmt.Sprint(v))
		}
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// randomPathGraph returns a multigraph of labels L and M and types A and B.
func randomPathGraph(t *testing.T, intN func(int) int) *lpg.Graph[string, float64] {
	t.Helper()
	nodes := 6 + intN(5)
	stmts := make([]string, 0, 3*nodes)
	for i := range nodes {
		stmts = append(stmts, fmt.Sprintf(`CREATE (%s {i: %d, k: %d})`, []string{":L", ":M", ":L:M", ""}[intN(4)], i, intN(3)))
	}
	for i := range 2 * nodes {
		stmts = append(stmts, fmt.Sprintf(`MATCH (a {i: %d}), (b {i: %d}) CREATE (a)-[:%s {i: %d, k: %d}]->(b)`,
			intN(nodes), intN(nodes), []string{"A", "B"}[intN(2)], i, intN(2)))
	}
	return buildAnchorGraph(t, stmts...)
}

// TestBoundEnd_RowsOfWrittenOrder compares a MATCH that ends at a bound node with the
// written plan, over graphs in which walking from that node wins.
func TestBoundEnd_RowsOfWrittenOrder(t *testing.T) {
	env := testfw.Begin(t)
	rnd := env.Rand()
	const v = `MATCH (v:V {k: 1}) MATCH `
	statements := []struct {
		name, query string
		fires       bool
	}{
		{"one node", v + `(c:C)-[:R]->(v) RETURN v.i, c.i`, true},
		{"relationship", v + `(c:C)-[r:R]->(v) RETURN r.i, startNode(r).i, endNode(r).i, type(r)`, true},
		{"written backwards", v + `(c:C)<-[r:R]-(v) RETURN r.i, startNode(r).i, c.i`, true},
		{"no label", v + `(c)-[r:R]->(v) RETURN r.i, c.i`, true},
		{"anonymous node", v + `(:C)-[r:R]->(v) RETURN r.i`, true},
		{"anonymous node without a label", v + `()-[r:R]->(v) RETURN r.i`, true},
		{"nothing named", v + `(:C)-[:R]->(v) RETURN count(*)`, true},
		{"one clause", `MATCH (v:V {k: 1}), (c:C)-[r:R]->(v) RETURN r.i, c.i`, true},
		{"filter above", v + `(c:C)-[r:R]->(v) WHERE c.k >= v.k AND r.i > 2 RETURN r.i, c.i`, true},
		{"projected node", `MATCH (v:V {k: 1}) WITH v, v.k AS k MATCH (c:C)-[r:R]->(v) RETURN r.i, c.i, k`, true},
		{"id", `MATCH (v:V) WHERE id(v) = @id MATCH (c:C)-[r:R]->(v) RETURN r.i, c.i`, true},
		{"filter of the clause", `MATCH (v:V) WHERE v.k = 1 AND v.i > 0 MATCH (c:C)-[r:R]->(v) RETURN r.i`, true},
		{"later clause", v + `(c:C)-[r:R]->(v) MATCH (c)-[s:R]->(w) RETURN r.i, s.i, w.i`, true},
		{"aggregate", v + `(c:C)-[r:R]->(v) RETURN v.i, count(r) AS n, min(c.k) AS m`, true},

		{"no type", v + `(c:C)-[r]->(v) RETURN r.i`, false},
		{"undirected", v + `(c:C)-[r:R]-(v) RETURN r.i`, false},
		{"node bound twice", `MATCH (v:V {k: 1})-[:R]->() MATCH (c:C)-[r:R]->(v) RETURN r.i`, false},
		{"longer path", v + `(c:C)-[r:R]->(x)-[s:R]->(v) RETURN r.i, s.i`, false},
		{"named path", v + `p = (c:C)-[r:R]->(v) RETURN r.i, [n IN nodes(p) | n.i] AS n`, false},
		{"renamed node", `MATCH (w:V {k: 1}) WITH w AS v MATCH (c:C)-[r:R]->(v) RETURN r.i`, false},
		{"computed node", `MATCH (v:V {k: 1}) WITH head([v]) AS v MATCH (c:C)-[r:R]->(v) RETURN r.i`, false},
		{"ties of a sort observed", v + `(c:C)-[r:R]->(v) RETURN r.i ORDER BY r.i`, false},
		{"order observed", v + `(c:C)-[r:R]->(v) RETURN r.i LIMIT 1000`, false},
	}
	rows, fired := make([]int, len(statements)), make([]int, len(statements))
	for range 4 {
		// Few nodes V hold few relationships; most relationships and nodes C are elsewhere.
		stmts := make([]string, 0, 28)
		stmts = append(stmts,
			`UNWIND range(1, 60) AS i CREATE (:C {i: i, k: i % 3})-[:R {i: 1000 + i}]->(:C {i: 100 + i, k: i % 2})`,
			`UNWIND range(1, 60) AS i CREATE (:C {i: 200 + i, k: i % 3})<-[:R {i: 2000 + i}]-(:W {i: i})`,
			`UNWIND range(0, 5) AS i CREATE (:V {i: i, k: i % 2})`,
			// The statement that names v by its id reads this one, whatever is drawn (rmp #4273).
			`MATCH (a:C {i: 1}), (b:V {i: 3}) CREATE (a)-[:R {i: 24}]->(b)`,
		)
		for i := range 24 {
			from, to := fmt.Sprintf(`(a:C {i: %d})`, 1+rnd.IntN(8)), fmt.Sprintf(`(b:V {i: %d})`, rnd.IntN(6))
			switch rnd.IntN(4) {
			case 0:
				from, to = to[:1]+"a"+to[2:], from[:1]+"b"+from[2:]
			case 1:
				from = fmt.Sprintf(`(a:V {i: %d})`, rnd.IntN(6)) // a loop, or another V
			}
			stmts = append(stmts, fmt.Sprintf(`MATCH %s, %s CREATE (a)-[:%s {i: %d}]->(b)`, from, to, []string{"R", "R", "S"}[rnd.IntN(3)], i))
		}
		g := buildAnchorGraph(t, stmts...)
		on := NewEngine(g)
		off := NewEngineWithOptions(g, EngineOptions{DisableAnchorSwap: true})
		id := sortedRows(t, off, `MATCH (v:V {i: 3}) RETURN id(v)`)[0]
		for i, s := range statements {
			s.query = strings.Replace(s.query, "@id", id, 1)
			before := anchorSwapBuildCount.Load()
			got := sortedRows(t, on, s.query)
			if anchorSwapBuildCount.Load() > before {
				fired[i]++
			}
			want := sortedRows(t, off, s.query)
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s\n got %v\nwant %v", s.name, s.query, got, want)
			}
			rows[i] += len(want)
		}
	}
	for i, s := range statements {
		if rows[i] == 0 {
			t.Errorf("%s returned no row in any round: the comparison proves nothing", s.name)
		}
		if s.fires != (fired[i] == 4) || !s.fires && fired[i] > 0 {
			t.Errorf("%s: walked from the bound node in %d of 4 rounds, want %v", s.name, fired[i], s.fires)
		}
	}
}

// TestBoundEnd_Accesses pins what both shapes read when a graph holds 500 pairs that do
// not match and 3 relationships that do, and that a node which receives more than the
// written plan reads keeps the written plan.
func TestBoundEnd_Accesses(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(buildAnchorGraph(t,
		`CREATE INDEX FOR (v:V) ON (v.k)`,
		`CREATE (v:V {k: 1}) WITH v UNWIND range(1, 3) AS i CREATE (:C {i: i})-[:R]->(v)`,
		`UNWIND range(1, 500) AS i CREATE (:C {i: -i})-[:R]->(:V {k: -i})`,
		`UNWIND range(1, 2000) AS i MATCH (v:V {k: 1}) CREATE (:X {i: i})-[:S]->(v)`,
		`MATCH (v:V {k: 1}) CREATE (:C {i: 0})-[:S]->(v)`,
	))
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
	for _, tc := range []struct{ query, written string }{
		{`MATCH (v:V {k: 1}) MATCH (c:C)-[:R]->(v) RETURN count(c) AS n`, `MATCH (v:V {k: 1}) MATCH (v)<-[:R]-(c:C) RETURN count(c) AS n`},
		{`MATCH (v:V {k: 1}) OPTIONAL MATCH p = (c:C)-[:R]->(v) RETURN count(p) AS n`, `MATCH (v:V {k: 1}) OPTIONAL MATCH p = (v)<-[:R]-(c:C) RETURN count(p) AS n`},
	} {
		if got, want := hits(tc.query), hits(tc.written); got != want || got > 50 {
			t.Errorf("%d accesses, %d when written from the bound node, want the same and few: %s", got, want, tc.query)
		}
		if got := strings.Join(sortedRows(t, e, tc.query), ","); !strings.Contains(got, "3") {
			t.Errorf("%s = %s, want 3", tc.query, got)
		}
	}
	before := anchorSwapBuildCount.Load()
	if got := sortedRows(t, e, `MATCH (v:V {k: 1}) MATCH (c:C)-[:S]->(v) RETURN c.i AS i`); len(got) != 1 {
		t.Errorf("%v, want one row", got)
	}
	if anchorSwapBuildCount.Load() != before {
		t.Error("the walk of 2001 relationships replaced a plan that reads 505 nodes and relationships")
	}
}
