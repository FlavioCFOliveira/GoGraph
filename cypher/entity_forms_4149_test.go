package cypher

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestOneEntityInEveryForm_4149: a column can hold one node as its id in one row and as a whole
// node in another. Every operator that keys, compares or orders by the entity takes the two for
// one: each statement gives what the same statement gives over the unique property i of the
// entity. A parallel scan below a hop of length zero or one split a node into two groups.
func TestOneEntityInEveryForm_4149(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// Every engine runs every statement in every way in the soak layer. In the short one a
	// statement in one way meets one of the five engines, and in the three ways three of them;
	// another seed gives it others.
	every := 5
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	graph := []string{
		"UNWIND range(1, 12) AS i CREATE (:N {i: i})",
		"MATCH (a:N), (b:N) WHERE b.i = a.i + 1 OR b.i = 2 * a.i OR a.i = 12 AND b.i = 3 CREATE (a)-[:R {i: a.i * 100 + b.i}]->(b)",
		"MATCH (a:N {i: 5}) CREATE (a)-[:R {i: 505}]->(a)",
	}
	g := lpgtest.StringFloat64(t)
	for _, q := range graph {
		runWrite(t, NewEngine(g), q)
	}
	engines := map[string]*Engine{
		"default": NewEngine(g), "serial": NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true}), "parallel": NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1}),
		"limited": NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1, MaxStatementMemory: 64 << 20}), "no hash join": NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1, DisableHashJoin: true}),
	}
	// Each source binds a and n, or r, in several forms: from a scan, a projection, a list, a
	// subquery, a hop of length zero, and a hop.
	nodes := []string{
		"MATCH (a)-[*0..1]->(n) ", "MATCH (a) WITH a MATCH (a)-[*0..1]->(n) ", "MATCH (a) WITH DISTINCT a MATCH (a)-[*0..2]->(n) ", "MATCH (a) WITH a, a.i AS ord ORDER BY ord MATCH (a)-[*0..1]-(n) ",
		"MATCH (a:N) WITH a MATCH p = (a)-[:R*0..1]->(n) ", "MATCH (a) WITH collect(a) AS l UNWIND l AS a MATCH (a)-[*0..1]->(n) ", "CALL { MATCH (a) RETURN a } MATCH (a)-[*0..1]->(n) ",
		"MATCH (a) WITH a MATCH (a)-[*0..1]->(n) WITH a, n ", "MATCH (a) WITH a MATCH (a)-[*0..1]->(m) WITH a, m MATCH (m)-[*0..1]->(n) ", "MATCH (a) WITH a, count(*) AS c MATCH (a)-[*0..1]->(n) ",
		"MATCH (a) WITH a OPTIONAL MATCH (a)-[*0..1]->(n) WHERE n.i > 3 ", "MATCH (a) WITH a MATCH (a)-->(b) WITH a, CASE WHEN a.i > 5 THEN a ELSE b END AS n ",
		"MATCH (a) WITH a MATCH (a)-[*0..1]->(m) WITH a, collect(m) AS l UNWIND l AS n ", "MATCH (a) WITH a CALL { WITH a RETURN a AS n UNION WITH a MATCH (a)-->(n) RETURN n } ",
		"MATCH (a) WITH a MATCH (a)-->(b) UNWIND [a, b, startNode([(a)-[r]->(b) | r][0])] AS n ", "MATCH (a) WITH a MATCH (a)-[*0..1]->(n) WHERE n.i > 0 AND a.i > 0 ",
	}
	rels := []string{
		"MATCH (a)-[n]->() ", "MATCH (a) WITH a MATCH (a)-[n]->() ", "MATCH (a)-[n]->() WITH a, n MATCH (a)-->() ", "MATCH p = (a)-[*1..2]->() UNWIND relationships(p) AS n ",
		"MATCH (a)-[r]->() WITH a, collect(r) AS l UNWIND l + l AS n ", "MATCH (a)-[r]->(b) CALL { WITH r RETURN r AS n UNION ALL WITH b MATCH (b)-[n]->() RETURN n } ", "MATCH (a) WITH a OPTIONAL MATCH (a)-[n]->() WHERE n.i > 300 ",
		"MATCH (a)-[q]->() WITH a, q MATCH (a)-[r]->() WITH a, CASE WHEN r.i % 2 = 0 THEN q ELSE r END AS n ",
	}
	// @ is the entity on one side, and its property on the other.
	uses := []string{
		"RETURN count(DISTINCT @) AS x", "WITH @ AS k, count(*) AS c RETURN c", "WITH @ AS k, 0 AS o, count(*) AS c RETURN c", "WITH a, @ AS k, count(*) AS c RETURN a.i AS a, c", "RETURN @ IS NULL AS o, count(DISTINCT @) AS x",
		"WITH @ AS k, collect(a.i) AS l RETURN size(l) AS x", "WITH @ AS k, sum(a.i) AS s, min(a.i) AS m RETURN s, m", "RETURN size(collect(DISTINCT @)) AS x", "RETURN a.i AS a, size(collect(DISTINCT @)) AS x",
		"WITH DISTINCT @ AS k RETURN count(*) AS x", "WITH DISTINCT a, @ AS k RETURN count(*) AS x", "WITH DISTINCT @ AS k WITH k, count(*) AS c RETURN sum(c) AS x", "WITH @ AS k WITH k, count(*) AS c RETURN c",
		"RETURN count(DISTINCT CASE WHEN a.i > 2 THEN @ END) AS x", "WITH CASE WHEN a.i > 2 THEN @ END AS k WITH DISTINCT k RETURN count(*) AS x", "WITH CASE WHEN a.i > 2 THEN @ END AS k, count(*) AS c RETURN c",
		"WITH collect(@) AS l UNWIND l AS k RETURN count(DISTINCT k) AS x", "WITH collect(@) AS l UNWIND l AS k WITH k, count(*) AS c RETURN c", "WITH collect(DISTINCT @) AS l UNWIND l + l AS k WITH k, count(*) AS c RETURN c",
		"WITH a, collect(@) AS l WITH l, count(*) AS c RETURN c", "WITH {k: @} AS m, count(*) AS c RETURN c", "WITH [@, 1] AS m, count(*) AS c RETURN c", "WITH DISTINCT [@] AS m RETURN count(*) AS x",
		"CALL { WITH n RETURN @ AS u UNION WITH n RETURN @ AS u } RETURN count(u) AS x", "WITH n, @ AS k ORDER BY k, a.i RETURN collect(n.i) AS x", "WITH n, @ AS k ORDER BY k DESC RETURN collect(n.i) AS x", "WITH n, @ AS k ORDER BY k LIMIT 7 RETURN collect(n.i) AS x",
		"WITH @ AS k ORDER BY k WITH collect(k) AS l RETURN [i IN range(1, size(l) - 1) | l[i] = l[i - 1]] AS x", "WITH collect(@) AS l RETURN [k IN l | size([j IN l WHERE j = k])] AS x", "WITH collect(@) AS l, @ AS k RETURN count(CASE WHEN k IN l THEN 1 END) AS x",
		"RETURN max(@) = min(@) AS x", "WITH @ AS k, a WITH k, count(DISTINCT a) AS c RETURN c", "WITH @ AS k, count(*) AS c WITH k, c ORDER BY k RETURN collect(c) AS x", "WITH @ AS k, a.i AS i RETURN COUNT { WITH k UNWIND [k, k] AS j RETURN DISTINCT j } AS x",
	}
	ask := func(e *Engine, how, query string) ([]string, error) {
		var r *Result
		var err error
		switch how {
		case "streamed":
			r, err = e.RunStreamed(context.Background(), query, nil)
		case "written": // a statement that writes, and changes nothing the uses read
			r, err = e.RunInTx(context.Background(), "CREATE (w:W) DELETE w WITH 1 AS w "+query, nil)
		default:
			r, err = e.Run(context.Background(), query, nil)
		}
		if err != nil {
			return nil, err
		}
		var rows []string
		for r.Next() {
			row := ""
			for i := range r.Columns() {
				row += fmt.Sprintf("%v|", r.ValueAt(i))
			}
			rows = append(rows, row)
		}
		slices.Sort(rows)
		return rows, errors.Join(r.Err(), r.Close())
	}
	compared, right := 0, map[string][]string{}
	check := func(name, how, query, byProperty string) {
		t.Helper()
		e := engines[name]
		got, err := ask(e, how, query)
		want, known := right[byProperty]
		var werr error
		if !known {
			want, werr = ask(engines["serial"], "run", byProperty)
			right[byProperty] = want
		}
		if err != nil || werr != nil {
			t.Fatalf("%s, %s: %v; %s: %v", name, query, err, byProperty, werr)
		}
		compared++
		if !slices.Equal(got, want) {
			t.Errorf("%s, %s, %s: %v, by the property %v", name, how, query, got, want)
		}
	}
	for a, name := range slices.Sorted(maps.Keys(engines)) {
		for b, how := range []string{"run", "streamed", "written"} {
			taken := func(source, use int) bool { return (a+b+source+use+shift)%every == 0 }
			for i, source := range slices.Concat(nodes, rels) {
				for j, use := range uses {
					if !taken(i, j) || i >= len(nodes) && strings.Contains(use, "ORDER BY k") {
						continue // the relationships are not made in the order of i
					}
					check(name, how, source+strings.ReplaceAll(use, "@", "n"), source+strings.ReplaceAll(use, "@", "n.i"))
				}
			}
			for i, source := range nodes {
				for j, use := range []string{
					"MATCH (m) WHERE m # n RETURN count(*) AS x", "MATCH (m)-->(o) WHERE m # n AND o # a RETURN count(*) AS x", "MATCH (m) WITH a, n, m WHERE n # m OR a # m RETURN count(*) AS x",
					"RETURN count(CASE WHEN a # n THEN 1 END) AS x", "RETURN size(collect(CASE WHEN EXISTS { MATCH (m) WHERE m # n AND NOT m # a } THEN 1 END)) AS x", "RETURN sum(COUNT { MATCH (n)-->(m) WHERE m # a }) AS x",
				} {
					if !taken(i, j) {
						continue
					}
					byProperty := use
					for _, pair := range []string{"m # n", "o # a", "n # m", "a # m", "a # n", "m # a"} {
						byProperty = strings.ReplaceAll(byProperty, pair, pair[:1]+".i = "+pair[4:]+".i")
					}
					check(name, how, source+strings.ReplaceAll(use, "#", "="), source+byProperty)
				}
			}
		}
	}
	t.Logf("%d comparisons", compared)
}

// TestFormsOfOneEntityAreEquivalent_4149: the forms in which a value is an entity are pairwise
// equivalent and hash alike, and none is the number of the id.
func TestFormsOfOneEntityAreEquivalent_4149(t *testing.T) {
	testfw.Begin(t)
	node, rel := expr.NodeValue{ID: 7, Labels: []string{"A"}, Properties: expr.MapValue{"i": expr.IntegerValue(1)}}, expr.RelationshipValue{ID: 7, Type: "R"}
	for name, forms := range map[string][]expr.Value{
		"node":         {node, expr.NodeValue{ID: 7}, expr.NodeValue{ID: 7, Deleted: true}, expr.NewLazyNodeValue(7, nil)},
		"relationship": {rel, expr.RelationshipValue{ID: 7}, expr.RelationshipValue{ID: 7, Deleted: true}},
	} {
		for i, a := range forms {
			for j, b := range forms {
				if !expr.Equivalent(a, b) || expr.EquivalentHash(a) != expr.EquivalentHash(b) || expr.Compare(a, b) != 0 {
					t.Errorf("%s: the forms %d and %d differ", name, i, j)
				}
			}
			if id := expr.IntegerValue(7); expr.Equivalent(a, id) || expr.Equivalent(id, a) {
				t.Errorf("%s: the form %d is the number of its id", name, i)
			}
			got := nodeAsID(a)
			if want := expr.Value(expr.IntegerValue(7)); name == "node" && got != want || name != "node" && !expr.Equivalent(got, a) {
				t.Errorf("%s: the form %d keys as %v", name, i, got)
			}
		}
	}
}
