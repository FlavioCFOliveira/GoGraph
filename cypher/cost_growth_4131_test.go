package cypher_test

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// crossed is the shape prefix + first×n + middle + second×n + suffix: a part that repeats and
// reads the names of another part that repeats. Every # is the number of the repetition.
func crossed(name, prefix, first, middle, second, suffix string) statementShape {
	return statementShape{name: name, text: func(n int) string {
		var b strings.Builder
		for _, p := range [][2]string{{prefix, first}, {middle, second}} {
			b.WriteString(p[0])
			for i := range n {
				b.WriteString(strings.ReplaceAll(p[1], "#", strconv.Itoa(i)))
			}
		}
		b.WriteString(suffix)
		return b.String()
	}}
}

// longLists are statements with a long list of different names, or with two lists of which one
// reads the other (rmp #4131). None has an operator for each part, as a list of patterns has: a row
// then passes all of them with all its columns, which the memory limit of a plan bounds. The parser
// allows 512 of `=` and IN, so no list of them is long.
var longLists = []statementShape{
	// Relationship types.
	numbered("types", "MATCH ()-[r:R", "|T#", "]->() RETURN count(r) AS x"),
	numbered("types expanded", "MATCH (a)-[r:R", "|T#", "]->(b) RETURN b.b AS x"),
	numbered("types of a variable length", "MATCH (a)-[r:R", "|T#", "*1..2]->(b) RETURN b.b AS x"),
	numbered("types of a pattern predicate", "MATCH (a) WHERE (a)-[:R", "|T#", "]->() RETURN a.b AS x"),
	numbered("types of a pattern comprehension", "MATCH (a) RETURN [(a)-[:R", "|T#", "]->(b)|b.b] AS x"),
	numbered("types of a count", "MATCH (a) RETURN count{(a)-[:R", "|T#", "]->()} AS x"),
	numbered("types of an exists", "MATCH (a) WHERE exists{(a)-[:R", "|T#", "]->()} RETURN a.b AS x"),
	numbered("types of an exists clause", "MATCH (a) WHERE exists{MATCH (a)-[:R", "|T#", "]->() RETURN 1 AS y} RETURN a.b AS x"),
	numbered("types of a shortest path", "MATCH (a) MATCH p=shortestPath((a)-[:R", "|T#", "*..3]->(a)) RETURN length(p) AS x"),
	numbered("type in a list", "MATCH ()-[r]->() WHERE type(r) IN ['R'", ",'T#'", "] RETURN count(r) AS x"),
	numbered("types optional", "MATCH (a) OPTIONAL MATCH (a)-[r:Q", "|T#", "]->(b) RETURN count(r) AS x"),

	// Labels.
	numbered("labels", "MATCH (a:A", ":L#", ") RETURN a"),
	numbered("labels of an end", "MATCH (a)-->(b:A", ":L#", ") RETURN b"),
	numbered("labels of a predicate", "MATCH (a) WHERE a:A", ":L#", " RETURN a"),
	numbered("labels denied", "MATCH (a) WHERE NOT a:A", ":L#", " RETURN a"),
	numbered("labels projected", "MATCH (a) RETURN a:A", ":L#", " AS x"),
	numbered("labels unnamed", "MATCH (a) RETURN a:A", ":L#", ""),
	numbered("labels of a pattern predicate", "MATCH (a) WHERE (a)-->(:A", ":L#", ") RETURN a"),
	numbered("labels of a comprehension", "MATCH (a) RETURN [(a)-->(b:A", ":L#", ")|b.b] AS x"),
	numbered("labels created", "CREATE (a:A", ":L#", ")"),
	numbered("labels merged", "MERGE (a:A", ":L#", ")"),
	numbered("labels set", "MATCH (a) SET a:A", ":L#", ""),
	numbered("labels set in items", "MATCH (a) SET a:A", ",a:L#", ""),
	numbered("labels removed", "MATCH (a) REMOVE a:Q", ":L#", ""),
	numbered("labels set by a merge", "MERGE (a:A) ON MATCH SET a:A", ":L#", ""),
	numbered("labels in a foreach", "MATCH (a) FOREACH (i IN [1]|SET a:A", ":L#", ")"),

	// Keys.
	numbered("keys matched", "MATCH (a {b:1", ",k#:1", "}) RETURN a.b AS x"),
	numbered("keys of a relationship", "MATCH ()-[a:R {b:1", ",k#:1", "}]->() RETURN a.b AS x"),
	numbered("keys of a pattern predicate", "MATCH (a) WHERE (a)-->({b:1", ",k#:1", "}) RETURN a.b AS x"),
	numbered("keys created", "CREATE (a {b:1", ",k#:1", "})"),
	numbered("keys created on a relationship", "CREATE ()-[:R {b:1", ",k#:1", "}]->()"),
	numbered("keys merged", "MERGE (a:A {b:1", ",k#:1", "})"),
	numbered("keys merged on a relationship", "MATCH (a) MERGE (a)-[:R {b:1", ",k#:1", "}]->(a)"),
	numbered("keys set by a map", "MATCH (a) SET a+={b:1", ",k#:1", "}"),
	numbered("keys removed", "MATCH (a) REMOVE a.q", ",a.k#", ""),
	numbered("keys selected", "MATCH (a) RETURN a{.b", ",.k#", "} AS x"),
	numbered("keys projected", "MATCH (a) RETURN a{.b", ",k#:a.b", "} AS x"),
	numbered("key in a list", "MATCH (a) WHERE a.b IN [1", ",#", "] RETURN a"),

	// Items.
	numbered("items", "MATCH (a) RETURN a.b AS x", ",a.k# AS x#", ""),
	numbered("items unnamed", "MATCH (a) RETURN a.b", ",a.k#", ""),
	numbered("items distinct", "MATCH (a) RETURN DISTINCT a.b AS x", ",a.k# AS x#", ""),
	numbered("items grouped", "MATCH (a) RETURN count(*) AS x", ",a.k# AS x#", ""),
	numbered("items summed", "MATCH (a) RETURN count(*) AS x", ",sum(a.k#) AS x#", ""),
	numbered("items summed unnamed", "MATCH (a) RETURN count(*)", ",sum(a.k#)", ""),
	numbered("sort keys", "MATCH (a) RETURN a.b AS x ORDER BY a.b", ",a.k#", ""),
	numbered("items computed", "MATCH (a) RETURN a.b AS x", ",toString(a.k#) AS x#", " ORDER BY x"),
	numbered("items grouped and computed", "MATCH (a) RETURN count(*) AS x", ",toString(a.k#) AS x#", " ORDER BY x"),
	numbered("items of literals", "RETURN 1 AS x", ",# AS x#", " ORDER BY x"),
	numbered("alternatives", "MATCH (a) RETURN CASE a.b", " WHEN # THEN '#'", " END AS x"),
	numbered("collected subqueries", "MATCH (a) RETURN 1 AS x", ",COLLECT{MATCH (a) RETURN a.k#} AS x#", ""),

	// Hops of a pattern.
	numbered("named hops merged", "MERGE (a:Q)", "-[r#:R {b:#}]->(n#:A)", ""),

	// A list that reads another one.
	crossed("columns united", "RETURN 1 AS x", ",# AS x#", " UNION RETURN 1 AS x", ",# AS x#", ""),
	crossed("names projected on", "WITH 1 AS a", ",# AS a#", " WITH a", ",a#", " RETURN a"),
	crossed("names in a case", "WITH 1 AS a", ",# AS a#", " WITH CASE a", " WHEN # THEN a#", " END AS b RETURN b"),
	crossed("names in subqueries", "WITH 1 AS a", ",# AS a#", " RETURN 1 AS x", ",COUNT{MATCH ({b:a#})} AS x#", ""),
	crossed("names in patterns", "MATCH (a) WITH a", ",a AS a#", " RETURN 1 AS x", ",size([(a#)-->(b)|b]) AS x#", ""),
	crossed("names in a call", "WITH 1 AS a", ",# AS a#", " CALL{WITH a", ",a#", " RETURN a AS b} RETURN b"),
	crossed("names in a call and a write", "MATCH (c) WITH c AS a", ",c AS a#", " CALL{WITH a", ",a#", " SET a.b=1 RETURN 1 AS b} RETURN b"),
	crossed("names in sort keys", "WITH 1 AS a", ",# AS a#", " RETURN a ORDER BY a", ",a#", ""),
	crossed("columns in sort keys", "MATCH (c) RETURN c.b AS a", ",c.k# AS a#", " ORDER BY a", ",a#", ""),
	crossed("groups and patterns", "MATCH (c) RETURN count(*) AS a, c", ",c.k# AS a#", "", ",[count(*),COUNT{(c)-->(:A#)}] AS b#", ""),
	crossed("groups and sums", "MATCH (c) RETURN count(*) AS a", ",c.k# AS a#", "", ",sum(c.k#) AS b#", ""),
	crossed("subquery projecting names", "WITH 1 AS a", ",# AS a#", " RETURN COLLECT{WITH a AS b", ",a# AS b#", " RETURN b} AS x"),
	crossed("merged maps reading", "MATCH (a) WITH a", ",a AS a#", " MERGE (:Q {b:1})", "-[:R {b:a#.b}]->(:Q {b:a#.b})", ""),
}

// TestCostGrowth_4131: a statement with a list four times as long allocates about four times as
// much. The square of the length allocates sixteen times as much, which the types of a pattern
// predicate did: 21 GB for 384 KB of them.
func TestCostGrowth_4131(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	e, err := growthEngine(t)
	if err != nil {
		t.Fatal(err)
	}
	const text = 10 << 10
	for _, s := range longLists {
		n := s.fitting(text)
		checkGrowth(t, e, s.name, n, s.text(n), s.text(4*n))
	}
}

// TestCarriedLabels_4131: a test of many labels that the node carries reads the node once, wherever
// the test stands, and sees the last label. A read of 80 KB for each of 20,000 labels took 1.6 GB.
func TestCarriedLabels_4131(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !cypher.InOwnProcess(t) { // it reads the allocations of the process
		return
	}
	e, err := growthEngine(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []statementShape{
		numbered("projected", "MATCH (a) RETURN a:A", ":L#", " AS x"),
		numbered("in a case", "MATCH (a) RETURN CASE WHEN a:A", ":L#", " THEN true END AS x"),
		numbered("in a quantifier", "MATCH (a) WITH collect(a) AS l RETURN all(a IN l WHERE a:A", ":L#", ") AS x"),
		numbered("of a whole node", "MATCH (a) WITH a, properties(a) AS p RETURN a:A", ":L#", " AS x"),
		numbered("denied", "MATCH (a) RETURN NOT (NOT a:A", ":L#", ") AS x"),
		numbered("filtered", "MATCH (a) WHERE a:A", ":L#", " RETURN true AS x"),
		numbered("at the end of a pattern", "MATCH (a) RETURN exists((a)-->(:A", ":L#", ")) AS x"),
		numbered("at the end of a pattern with a key", "MATCH (a) RETURN exists((a)-->(:A", ":L#", " {b:1})) AS x"),
	} {
		for _, n := range []int{5, 12, 13, 1000, 20_000} {
			if n == 20_000 && s.name != "projected" && s.name != "at the end of a pattern" {
				continue
			}
			if err := prepareGrowth(e); err != nil {
				t.Fatal(err)
			}
			if err := finishShape(e.RunInTx(t.Context(), numbered("", "MATCH (a) SET a:A", ":L#", "").text(n), nil)); err != nil {
				t.Fatal(err)
			}
			for _, want := range []bool{true, false} {
				if !want {
					if err := finishShape(e.RunInTx(t.Context(), "MATCH (a) REMOVE a:L"+strconv.Itoa(n-1), nil)); err != nil {
						t.Fatal(err)
					}
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				res, err := e.Run(t.Context(), s.text(n), nil)
				if err != nil {
					t.Fatal(err)
				}
				got := res.Next() && res.ValueAt(0) == expr.BoolValue(true)
				err = errors.Join(res.Err(), res.Close())
				runtime.ReadMemStats(&after)
				if err != nil || got != want {
					t.Errorf("%s, %d labels: %v, error %v, want %v", s.name, n, got, err, want)
				}
				if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 200 {
					t.Errorf("%s: %d labels allocate %d MB", s.name, n, mb)
				}
			}
		}
	}
}

// checkGrowth compares what short, with a list of n parts, and long, with 4n, allocate.
//
// The store works in the background too, and what it allocates counts with the statement it falls into: the
// purge of the versions of 7,556 labels as much as the statement itself. So growth that is too large is
// measured again. That of the statement is there every time.
func checkGrowth(t *testing.T, e *cypher.Engine, name string, n int, short, long string) {
	t.Helper()
	var few, many uint64
	var growth float64
	for range 4 {
		var err error
		if few, err = statementCost(e, short); err != nil {
			t.Errorf("%s: %d parts: %v", name, n, err)
			return
		}
		if many, err = statementCost(e, long); err != nil {
			t.Errorf("%s: %d parts: %v", name, 4*n, err)
			return
		}
		if growth = float64(many) / float64(max(few, 1)); growth <= 7 || many <= 8<<20 {
			return
		}
	}
	t.Errorf("%s: %d parts allocate %d KB and %d parts %d KB: %.1f times as much", name, n, few>>10, 4*n, many>>10, growth)
}

func growthEngine(t *testing.T) (*cypher.Engine, error) {
	g, err := newShapeGraph()
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = g.Close() })
	return cypher.NewEngine(g), nil
}

// prepareGrowth leaves one node with a loop in the graph.
func prepareGrowth(e *cypher.Engine) error {
	for _, q := range []string{"MATCH (n) DETACH DELETE n", "CREATE (a:A {b: 1})-[:R]->(a)"} {
		if err := finishShape(e.RunInTx(context.Background(), q, nil)); err != nil {
			return err
		}
	}
	return nil
}

// statementCost runs q on the graph of [prepareGrowth] and returns the bytes it allocates.
func statementCost(e *cypher.Engine, q string) (alloc uint64, err error) {
	if err := prepareGrowth(e); err != nil {
		return 0, err
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = finishShape(e.RunInTx(context.Background(), q, nil))
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, err
}

// TestLongKeyLists_4131: every key of a long map counts, the last one too.
func TestLongKeyLists_4131(t *testing.T) {
	testfw.Begin(t).Parallel()
	e, err := growthEngine(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{31, 32, 33, 64, 65, 200} {
		keys := numbered("", "{b:1", ",k#:#", "}").text(n)
		if err := finishShape(e.RunInTx(t.Context(), "MATCH (n) DETACH DELETE n", nil)); err != nil {
			t.Fatal(err)
		}
		if err := finishShape(e.RunInTx(t.Context(), "CREATE (a:A "+keys+")-[:R "+keys+"]->(:B)", nil)); err != nil {
			t.Fatal(err)
		}
		for _, at := range []int{0, 30, 31, n / 2, n - 1} {
			last := ",k" + strconv.Itoa(at) + ":" + strconv.Itoa(at)
			for _, k := range []struct {
				keys string
				want int
			}{{keys, 1}, {strings.Replace(keys, last, last+"+1", 1), 0}, {strings.Replace(keys, last, ",q:1", 1), 0}} {
				if at >= n || k.want == 0 && k.keys == keys {
					continue
				}
				for _, q := range []string{
					"MATCH (a " + k.keys + ") RETURN a", "MATCH (a:A " + k.keys + ") RETURN a", "MATCH ()-[r:R " + k.keys + "]->() RETURN r",
					"MATCH ()-[r:R*1..2 " + k.keys + "]->() RETURN r", "MATCH (a) WHERE (a)-[:R " + k.keys + "]->() RETURN a",
				} {
					res, err := e.Run(t.Context(), q, nil)
					if err != nil {
						t.Fatal(err)
					}
					rows := 0
					for res.Next() {
						rows++
					}
					if err := errors.Join(res.Err(), res.Close()); err != nil || rows != k.want {
						t.Errorf("%d keys, %d changed, %.24s: %d rows, error %v, want %d", n, at, q, rows, err, k.want)
					}
				}
			}
		}
	}
}
