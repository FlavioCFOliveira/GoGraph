package cypher

// lazy_node_list_test.go — every observation of a node held in a collect(n)
// list answers exactly as the whole node did (rmp #3339): the same statement on
// the same graph, against an engine whose lists hold whole nodes
// (disableLazyNodeListsForTest), returns the same rows, the same errors, and no
// lazy value.
//
// Layer: short.

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
)

// renderLazyListValue renders v with everything a whole node carries — id,
// labels, every property — so two results compare equal only when every node
// in them is whole and identical. A lazy node renders as LAZY, which no
// expected result contains.
func renderLazyListValue(b *strings.Builder, v expr.Value) {
	switch t := v.(type) {
	case nil:
		b.WriteString("<nil>")
	case *expr.LazyNodeValue:
		fmt.Fprintf(b, "LAZY(%d)", t.ID())
	case expr.NodeValue:
		labels := slices.Clone(t.Labels)
		slices.Sort(labels)
		fmt.Fprintf(b, "N(%d%v ", t.ID, labels)
		renderLazyListValue(b, t.Properties)
		b.WriteString(")")
	case expr.ListValue:
		b.WriteString("[")
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			renderLazyListValue(b, e)
		}
		b.WriteString("]")
	case expr.MapValue:
		b.WriteString("{")
		for i, k := range slices.Sorted(maps.Keys(t)) {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(k + ": ")
			renderLazyListValue(b, t[k])
		}
		b.WriteString("}")
	default:
		fmt.Fprintf(b, "%T:%v", v, v)
	}
}

// lazyListRun runs q on e and renders its rows, in order, or its error.
func lazyListRun(t *testing.T, e *Engine, q string, params map[string]expr.Value) []string {
	t.Helper()
	res, err := e.Run(context.Background(), q, params)
	if err != nil {
		return []string{"ERROR " + err.Error()}
	}
	defer func() { _ = res.Close() }()
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			renderLazyListValue(&b, res.ValueAt(i))
			b.WriteString(" | ")
		}
		rows = append(rows, b.String())
	}
	if err := res.Err(); err != nil {
		rows = append(rows, "ERROR "+err.Error())
	}
	return rows
}

// lazyListEngines returns an engine with lazy node lists and one whose lists
// hold whole nodes, over one fixture graph, both with the test procedure
// test.lazyList.echo(list) that yields its argument and the size of its first
// node's property map.
func lazyListEngines(t *testing.T) (lazy, whole *Engine) {
	t.Helper()
	g := lazyListGraph(t, lazyListFew)
	lazy, whole = NewEngine(g), NewEngine(g)
	whole.disableLazyNodeListsForTest = true
	for _, e := range []*Engine{lazy, whole} {
		err := e.procReg.Register(procs.Signature{
			Namespace: []string{"test", "lazyList"},
			Name:      "echo",
			Inputs:    []expr.Kind{expr.KindList},
			Outputs:   []procs.NamedType{{Name: "value", Kind: expr.KindList}, {Name: "props", Kind: expr.KindInteger}},
		}, func(_ context.Context, args []expr.Value) ([][]expr.Value, error) {
			lv, _ := args[0].(expr.ListValue)
			props := int64(-1)
			if len(lv) > 0 {
				// A procedure receives whole nodes: a lazy one has no map.
				if nv, ok := lv[0].(expr.NodeValue); ok {
					props = int64(len(nv.Properties))
				}
			}
			return [][]expr.Value{{args[0], expr.IntegerValue(props)}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return lazy, whole
}

// lazyListPrefix binds cs to the contracts of each district, in key order, and
// d to the district.
const lazyListPrefix = `MATCH (c:Contract)-[:EXECUTED_IN]->(d:District) WITH d, c ORDER BY c.key WITH d, collect(c) AS cs `

// lazyListEquivalence lists, per observation kind, statements that read a
// collected list of nodes.
var lazyListEquivalence = []struct{ kind, q string }{
	{"property access", lazyListPrefix + `RETURN d.key AS k, reduce(t = 0.0, x IN cs | t + x.price) AS s, [x IN cs | x.key] AS ks, [x IN cs | x['f01']] AS f, cs[0][$k] AS dyn ORDER BY k`},
	{"label test", lazyListPrefix + `RETURN d.key AS k, [x IN cs WHERE x:Contract | x.key][0..3] AS ks, any(x IN cs WHERE x:District) AS a, all(x IN cs WHERE x:Contract) AS b ORDER BY k`},
	{"RETURN list", lazyListPrefix + `RETURN d.key AS k, cs ORDER BY k`},
	{"RETURN element", lazyListPrefix + `RETURN d.key AS k, cs[0] AS first, head(cs) AS h, last(cs) AS l, cs[1..3] AS sl, tail(cs)[0] AS t, reverse(cs)[0] AS r ORDER BY k`},
	{"reduce returns node", lazyListPrefix + `RETURN d.key AS k, reduce(m = null, x IN cs | CASE WHEN m IS NULL OR x.price > m.price THEN x ELSE m END) AS top ORDER BY k`},
	{"CASE element", lazyListPrefix + `RETURN d.key AS k, CASE WHEN size(cs) > 1 THEN cs[1] ELSE cs[0] END AS c ORDER BY k`},
	{"equality", lazyListPrefix + `RETURN d.key AS k, cs[0] = cs[0] AS e1, cs[0] = cs[1] AS e2, cs[0] <> cs[1] AS e3, cs[0] IN cs AS i1, d IN cs AS i2, cs = cs AS e4, cs = [x IN cs | x] AS e5, [cs[0]] = [head(cs)] AS e6 ORDER BY k`},
	{"comparison", lazyListPrefix + `RETURN d.key AS k, cs[0] < cs[1] AS lt, cs < cs AS llt ORDER BY k`},
	{"ORDER BY list", lazyListPrefix + `RETURN d.key AS k, [x IN cs | x.key][0] AS f ORDER BY cs DESC`},
	{"ORDER BY element", lazyListPrefix + `UNWIND range(0, 2) AS i RETURN d.key AS k, i ORDER BY cs[i] DESC, k`},
	{"min max", lazyListPrefix + `RETURN min(cs) AS mn, max(cs) AS mx, min(cs[0]) AS m0, max(head(cs)) AS m1`},
	{"DISTINCT", lazyListPrefix + `UNWIND range(0, 2) AS i WITH DISTINCT d, cs RETURN d.key AS k, size(cs) AS n ORDER BY k`},
	{"DISTINCT list values", lazyListPrefix + `UNWIND [cs, cs] AS l RETURN DISTINCT [x IN l | x][0..2] AS l2 ORDER BY l2[0].key`},
	{"collect DISTINCT", `MATCH (c:Contract)-[:EXECUTED_IN]->(d:District) WITH d, collect(DISTINCT c) AS cs, collect(c) AS all RETURN d.key AS k, size(cs) AS n, size(all) AS m, cs = all AS same ORDER BY k`},
	{"grouping key", lazyListPrefix + `UNWIND range(0, 1) AS i WITH cs, count(*) AS n RETURN size(cs) AS s, n ORDER BY s`},
	{"grouping key element", lazyListPrefix + `UNWIND range(0, 1) AS i WITH head(cs) AS h, count(*) AS n RETURN h, n ORDER BY h.key`},
	{"labels properties keys", lazyListPrefix + `RETURN d.key AS k, [x IN cs | labels(x)][0] AS l, [x IN cs | properties(x)][0] AS p, [x IN cs | size(keys(x))] AS ks, [x IN cs | 'price' IN keys(x) AND NOT 'nope' IN keys(x)][0] AS kp ORDER BY k`},
	{"id elementId", lazyListPrefix + `RETURN d.key AS k, [x IN cs | id(x)] AS ids, [x IN cs | elementId(x)][0..2] AS eids ORDER BY k`},
	{"toString of node", lazyListPrefix + `RETURN toString(cs[0]) AS s`},
	{"toString of property", lazyListPrefix + `RETURN d.key AS k, [x IN cs | toString(x.price)][0..3] AS s ORDER BY k`},
	{"map projection", lazyListPrefix + `RETURN d.key AS k, [x IN cs | x {.key, .price}][0] AS m, [x IN cs | x {.*}][0] AS all ORDER BY k`},
	{"IS NULL", lazyListPrefix + `RETURN d.key AS k, cs[0] IS NULL AS a, cs[1000] IS NULL AS b, [x IN cs WHERE x IS NOT NULL | 1] AS c, head(cs) IS NOT NULL AS e ORDER BY k`},
	{"pattern endpoint after WITH", lazyListPrefix + `WITH d, cs[0] AS x MATCH (x)-[:EXECUTED_IN]->(y) RETURN x, y.key AS yk ORDER BY yk`},
	{"pattern endpoint after UNWIND", lazyListPrefix + `UNWIND cs AS x MATCH (x)-[:EXECUTED_IN]->(y) RETURN x.key AS xk, y.key AS yk ORDER BY xk LIMIT 5`},
	{"pattern in expression", lazyListPrefix + `RETURN d.key AS k, [x IN cs | size([(x)-[:EXECUTED_IN]->(y) | y])] AS n, [x IN cs WHERE (x)-[:EXECUTED_IN]->(:District) | x.key][0] AS f, [x IN cs WHERE EXISTS { MATCH (x)-[:EXECUTED_IN]->(:District) } | 1][0] AS g ORDER BY k`},
	{"UNWIND", lazyListPrefix + `UNWIND cs AS x RETURN x ORDER BY x.key LIMIT 7`},
	{"path from UNWIND element", lazyListPrefix + `UNWIND cs AS x MATCH p = (x)-[:EXECUTED_IN]->(y) RETURN p ORDER BY x.key LIMIT 3`},
	{"variable-length from UNWIND element", lazyListPrefix + `UNWIND cs AS x MATCH p = (x)-[:EXECUTED_IN|PART_OF*1..2]->(y) RETURN x.key AS xk, y.key AS yk, length(p) AS l, p ORDER BY xk, yk LIMIT 6`},
	{"shortest path from UNWIND element", lazyListPrefix + `UNWIND cs[0..2] AS x MATCH (z:District) MATCH p = shortestPath((x)-[*..3]-(z)) RETURN x.key AS xk, z.key AS zk, length(p) AS l, nodes(p)[0] AS n0 ORDER BY xk, zk`},
	{"element grouping after UNWIND", lazyListPrefix + `UNWIND cs AS x WITH x, count(*) AS n RETURN x, n ORDER BY x.key LIMIT 3`},
	{"path from WITH element", lazyListPrefix + `WITH d, cs[0] AS x MATCH p = (x)-[:EXECUTED_IN]->(y) RETURN p, nodes(p)[0] = x AS same ORDER BY d.key`},
	{"UNWIND nested", lazyListPrefix + `UNWIND [cs] AS l RETURN d.key AS k, l ORDER BY k`},
	{"nested lists and maps", lazyListPrefix + `RETURN d.key AS k, [cs[0..2], {a: cs[0], l: [x IN cs[0..2] | {n: x, p: [x]}]}] AS nest ORDER BY k`},
	{"WITH pass-through", lazyListPrefix + `WITH d, cs WHERE size(cs) > 1 WITH d, cs, cs[0] AS f ORDER BY d.key WITH d, cs, f RETURN d.key AS k, cs, f`},
	{"subquery import", lazyListPrefix + `CALL { WITH cs UNWIND cs AS x RETURN collect(x.key)[0] AS f } RETURN d.key AS k, f ORDER BY k`},
	{"COLLECT subquery", lazyListPrefix + `RETURN d.key AS k, COLLECT { UNWIND cs AS x RETURN x }[0] AS f ORDER BY k`},
	{"procedure argument", lazyListPrefix + `CALL test.lazyList.echo(cs) YIELD value, props RETURN d.key AS k, props, value ORDER BY k`},
	{"collect of lists", lazyListPrefix + `RETURN collect(cs) AS all`},
	{"list concatenation", lazyListPrefix + `RETURN d.key AS k, (cs + cs[0])[-1] AS a, size(cs + cs) AS n ORDER BY k`},
	{"arithmetic error", lazyListPrefix + `RETURN cs[0] + 1 AS bad`},
	{"string error", lazyListPrefix + `RETURN 'x' + cs[0] AS bad`},
	{"size of node", lazyListPrefix + `RETURN size(cs[0]) AS bad`},
}

// TestLazyNodeList_SameAsWholeNodes is the equivalence gate: every statement
// returns the same rendered rows, or the same error, with lazy lists as with
// whole nodes, and no row holds a lazy value.
func TestLazyNodeList_SameAsWholeNodes(t *testing.T) {
	t.Parallel()
	lazy, whole := lazyListEngines(t)
	params := map[string]expr.Value{"k": expr.StringValue("price")}
	for _, tc := range lazyListEquivalence {
		got, want := lazyListRun(t, lazy, tc.q, params), lazyListRun(t, whole, tc.q, params)
		if len(want) == 0 {
			t.Errorf("%s: the whole-node engine returned no row: %s", tc.kind, tc.q)
			continue
		}
		if !slices.Equal(got, want) {
			n := min(len(got), len(want), 2)
			t.Errorf("%s: %s\n lazy %d rows %v\nwhole %d rows %v", tc.kind, tc.q, len(got), got[:n], len(want), want[:n])
		}
		for _, r := range got {
			if strings.Contains(r, "LAZY(") {
				t.Errorf("%s: a lazy value left the statement: %.200s", tc.kind, r)
				break
			}
		}
	}
}

// TestLazyNodeList_StreamedResolves checks a streamed Result resolves its rows
// before the caller reads them, by every accessor.
func TestLazyNodeList_StreamedResolves(t *testing.T) {
	t.Parallel()
	lazy, whole := lazyListEngines(t)
	q := lazyListPrefix + `RETURN d.key AS k, cs, {n: cs[0], l: [cs]} AS m ORDER BY k`
	want := lazyListRun(t, whole, q, nil)
	res, err := lazy.RunStreamed(context.Background(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	var got []string
	for res.Next() {
		var b strings.Builder
		rec := res.Record()
		for i, c := range res.Columns() {
			renderLazyListValue(&b, res.ValueAt(i))
			b.WriteString(" | ")
			var r strings.Builder
			rv, _ := rec[c].(expr.Value)
			renderLazyListValue(&r, rv)
			if strings.Contains(r.String(), "LAZY(") {
				t.Fatalf("Record()[%q] holds a lazy value", c)
			}
		}
		got = append(got, b.String())
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("streamed:\n got %v\nwant %v", got, want)
	}
}

// TestLazyNodeList_WriteStatementUnchanged checks the snapshot contract on a
// writing statement: a write after the collect inside the same statement is
// observed exactly as with whole nodes — a writing statement builds no lazy
// node, so the list holds what collect(n) built before the write.
func TestLazyNodeList_WriteStatementUnchanged(t *testing.T) {
	t.Parallel()
	q := lazyListPrefix + `UNWIND cs AS x SET x.price = x.price + 1000
WITH d, cs, collect(x.price) AS after
RETURN d.key AS k, reduce(t = 0.0, y IN cs | t + y.price) AS before, after[0] AS a0, cs[0] AS c0 ORDER BY k`
	var outs [2][]string
	for i, disable := range []bool{false, true} {
		e := NewEngine(lazyListGraph(t, lazyListFew))
		e.disableLazyNodeListsForTest = disable
		res, err := e.RunInTx(context.Background(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		for res.Next() {
			var b strings.Builder
			for j := range res.Columns() {
				renderLazyListValue(&b, res.ValueAt(j))
				b.WriteString(" | ")
			}
			outs[i] = append(outs[i], b.String())
		}
		if err := res.Err(); err != nil {
			t.Fatal(err)
		}
		_ = res.Close()
	}
	// The two engines run over twin graphs, and the paged engine assigns node
	// ids in no fixed order (FINDING 5763): compare the rows without node ids.
	nodeID := regexp.MustCompile(`N\(\d+`)
	for i := range outs {
		for j := range outs[i] {
			outs[i][j] = nodeID.ReplaceAllString(outs[i][j], "N(")
		}
	}
	if len(outs[1]) == 0 || !slices.Equal(outs[0], outs[1]) {
		t.Fatalf("write statement:\n lazy %v\nwhole %v", outs[0], outs[1])
	}
}

// TestLazyNodeList_ResolvesAtSnapshot checks that a lazy node resolves at its
// statement's snapshot: a read transaction opened before a committed write
// observes the pre-write contracts in a collected list, through reduce() and
// whole in its result, exactly as the whole-node engine does.
func TestLazyNodeList_ResolvesAtSnapshot(t *testing.T) {
	t.Parallel()
	lazy, whole := lazyListEngines(t)
	ctx := context.Background()
	q := lazyListPrefix + `RETURN d.key AS k, reduce(t = 0.0, x IN cs | t + x.price) AS s, cs[0] AS c0 ORDER BY k`
	before := lazyListRun(t, whole, q, nil)
	var txs [2]*ExplicitTx
	for i, e := range []*Engine{lazy, whole} {
		tx, err := e.BeginReadTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		txs[i] = tx
	}
	w, err := lazy.RunInTx(ctx, `MATCH (c:Contract) SET c.price = c.price + 1000, c.f00 = 'changed'`, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	for i, tx := range txs {
		res, err := tx.Exec(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for res.Next() {
			var b strings.Builder
			for j := range res.Columns() {
				renderLazyListValue(&b, res.ValueAt(j))
				b.WriteString(" | ")
			}
			got = append(got, b.String())
		}
		_ = res.Close()
		if !slices.Equal(got, before) {
			t.Fatalf("engine %d inside the read transaction:\n got %v\nwant %v", i, got, before)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if after := lazyListRun(t, lazy, q, nil); slices.Equal(after, before) {
		t.Fatal("the write is not visible after the transaction: the test proves nothing")
	}
}
