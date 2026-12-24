package onerule_test

// The places that decide, and what they are asked.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

const (
	// filler nodes and relationships without the property: the planner takes a range
	// seek from 64 entities of a label on.
	filler = 80
	// shownPerPlace bounds the disagreements printed for one place.
	shownPerPlace = 4
	// shortSample is the number of values of any kind the short layer asks the stored places
	// for, beside the zoned ones.
	shortSample = 1
)

type params = map[string]expr.Value

// bench is a store, engines over it and the values of the table.
type bench struct {
	t    *testing.T
	ctx  context.Context //nolint:containedctx // the test's, for every statement of its goroutine
	r    *rand.Rand
	s    *storetest.Store[string, float64]
	eng  *cypher.Engine // as a user has it
	scan *cypher.Engine // without seeks
	vals []expr.Value
	list expr.ListValue // vals
	// The rule over all pairs; an order the rule leaves open is that of the operators.
	eq    [][]bool
	order [][]ordering
	bad   map[string]int
}

func open(t *testing.T) *bench {
	env := testfw.Begin(t)
	s := storetest.Open[string, float64](t, env)
	t.Cleanup(func() { // after the engines, before the epilogue of the store
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	engine := func(o cypher.EngineOptions) *cypher.Engine {
		e := cypher.NewEngineWithOptions(s.Opened().Graph(), o)
		t.Cleanup(func() {
			if err := e.Close(); err != nil {
				t.Errorf("engine close: %v", err)
			}
		})
		return e
	}
	b := &bench{
		t: t, ctx: t.Context(), r: env.Rand(), s: s, bad: map[string]int{},
		eng: engine(cypher.EngineOptions{}),
		scan: engine(cypher.EngineOptions{
			DisableIndexSeek: true, DisableRangeIndexSeek: true, DisablePrefixIndexSeek: true, DisableRelationshipIndexSeek: true,
			DisableHashJoin: true, DisableExpandLabelPush: true, DisableExpandIntoSeek: true,
		}),
	}
	for _, text := range table {
		b.vals = append(b.vals, b.must("RETURN "+text, nil)[0][0])
	}
	b.list = expr.ListValue(b.vals)
	b.eq, b.order = make([][]bool, len(b.vals)), make([][]ordering, len(b.vals))
	for i, a := range b.vals {
		b.order[i] = make([]ordering, len(b.vals))
		for _, row := range b.pairs(a, "a < b, a <= b, a > b, a >= b") {
			j := index(row[0])
			o := order(a, b.vals[j])
			for k, v := range []*verdict{&o.lt, &o.le, &o.gt, &o.ge} {
				if *v == unset {
					*v = verdictOf(row[1+k])
				}
			}
			b.order[i][j] = o
			b.eq[i] = append(b.eq[i], equal(a, b.vals[j]))
		}
	}
	return b
}

// run returns the rows of one statement.
func run(do func(string, params) (*cypher.Result, error), q string, p params) ([][]expr.Value, error) {
	res, err := do(q, p)
	if err != nil {
		return nil, err
	}
	var out [][]expr.Value
	for res.Next() {
		row := make([]expr.Value, len(res.Columns()))
		for i := range row {
			row[i] = res.ValueAt(i)
		}
		out = append(out, row)
	}
	return out, errors.Join(res.Err(), res.Close())
}

func (b *bench) in(e *cypher.Engine) func(string, params) (*cypher.Result, error) {
	return func(q string, p params) (*cypher.Result, error) { return e.RunInTx(b.ctx, q, p) }
}

func (b *bench) must(q string, p params) [][]expr.Value {
	b.t.Helper()
	rows, err := run(b.in(b.eng), q, p)
	if err != nil {
		b.t.Fatalf("%s: %v", q, err)
	}
	return rows
}

// inTx runs statements in a transaction and rolls it back.
func (b *bench) inTx(q string, p params) ([][]expr.Value, error) {
	tx, err := b.eng.BeginTx(b.ctx)
	if err != nil {
		return nil, err
	}
	rows, err := run(tx.Exec, q, p)
	return rows, errors.Join(err, tx.Rollback())
}

// pairs evaluates what for a and every value b, a row for each, after the number of b.
func (b *bench) pairs(a expr.Value, what string) [][]expr.Value {
	return b.must("UNWIND range(0, size($l) - 1) AS j WITH j, $a AS a, $l[j] AS b RETURN j, "+what, params{"a": a, "l": b.list})
}

func index(v expr.Value) int {
	i, ok := v.(expr.IntegerValue)
	if !ok {
		return -1
	}
	return int(i)
}

func verdictOf(v expr.Value) verdict {
	switch v {
	case expr.Value(expr.BoolValue(true)):
		return yes
	case expr.Value(expr.BoolValue(false)):
		return no
	}
	if expr.IsNull(v) {
		return null
	}
	return verdict(v.String())
}

// disagree reports that place gives got for the values i and j, and the rule want.
func (b *bench) disagree(place string, i, j int, got, want any) {
	b.t.Helper()
	b.bad[place]++
	if b.bad[place] <= shownPerPlace {
		b.t.Errorf("%s: a = %.70s, b = %.70s: %v, the rule says %v", place, table[i], table[j], got, want)
	}
}

func (b *bench) summary() {
	for _, p := range slices.Sorted(maps.Keys(b.bad)) {
		b.t.Logf("%d disagreements: %s", b.bad[p], p)
	}
}

// TestExpressions compares every expression that holds a comparison.
func TestExpressions(t *testing.T) {
	b := open(t)
	defer b.summary()
	same := func(_ ordering, e bool) verdict { return say(e) }
	not := func(v func(ordering, bool) verdict) func(ordering, bool) verdict {
		return func(o ordering, e bool) verdict {
			return map[verdict]verdict{yes: no, no: yes, null: null}[v(o, e)]
		}
	}
	lt := func(o ordering, _ bool) verdict { return o.lt }
	le := func(o ordering, _ bool) verdict { return o.le }
	gt := func(o ordering, _ bool) verdict { return o.gt }
	ge := func(o ordering, _ bool) verdict { return o.ge }
	exprs := []struct {
		text string
		want func(ordering, bool) verdict
	}{
		{"a = b", same}, {"b = a", same}, {"a <> b", not(same)}, {"NOT a = b", not(same)}, {"a IN [b]", same}, {"a IN ['no', b]", same},
		{"[a] = [b]", same}, {"[a, 1] = [b, 1.0]", same}, {"{k: a} = {k: b}", same}, {"CASE a WHEN b THEN true ELSE false END", same},
		{"any(x IN [b] WHERE x = a)", same}, {"none(x IN [b] WHERE x = a)", not(same)}, {"single(x IN [a] WHERE x = b)", same}, {"size([x IN [b] WHERE x = a]) = 1", same},
		{"a < b", lt}, {"b > a", lt}, {"a <= b", le}, {"b >= a", le}, {"a > b", gt}, {"b < a", gt}, {"a >= b", ge}, {"b <= a", ge}, {"NOT a < b", not(lt)},
	}
	text := make([]string, len(exprs))
	for i, e := range exprs {
		text[i] = e.text
	}
	for i, a := range b.vals {
		for _, row := range b.pairs(a, strings.Join(text, ", ")) {
			j := index(row[0])
			for k, e := range exprs {
				if got, want := verdictOf(row[1+k]), e.want(b.order[i][j], b.eq[i][j]); got != want {
					b.disagree(e.text, i, j, got, want)
				}
			}
		}
	}
	t.Logf("%d values, %d pairs, %d expressions", len(b.vals), len(b.vals)*len(b.vals), len(exprs))
}

// TestRows compares the operators that take rows: DISTINCT, grouping, ORDER BY, min and max.
func TestRows(t *testing.T) {
	b := open(t)
	defer b.summary()
	for i, a := range b.vals {
		rows := b.must(`UNWIND range(0, size($l) - 1) AS j WITH j, $a AS a, $l[j] AS b
CALL { WITH a, b UNWIND [a, b] AS x RETURN count(DISTINCT x) AS c1 }
CALL { WITH a, b UNWIND [a, b] AS x WITH DISTINCT x RETURN count(*) AS c2 }
CALL { WITH a, b UNWIND [a, b] AS x WITH x, count(*) AS c RETURN count(*) AS c3 }
CALL { WITH a, b UNWIND [a, b] AS x RETURN size(collect(DISTINCT x)) AS c4 }
CALL { WITH a, b UNWIND [[a, 0], [b, 1]] AS x WITH x[0] AS v, x[1] AS k ORDER BY v RETURN collect(k)[0] AS o1 }
CALL { WITH a, b UNWIND [[a, 0], [b, 1]] AS x WITH x[0] AS v, x[1] AS k ORDER BY v LIMIT 1 RETURN collect(k)[0] AS o2 }
CALL { WITH a, b UNWIND [[a, 0], [b, 1]] AS x WITH x[0] AS v, x[1] AS k ORDER BY v DESC RETURN collect(k)[1] AS o3 }
CALL { WITH a, b UNWIND [a, b] AS x RETURN min(x) AS lo, max(x) AS hi }
RETURN j, c1, c2, c3, c4, o1, o2, o3, lo, hi`, params{"a": a, "l": b.list})
		for _, row := range rows {
			j := index(row[0])
			groups := 2
			if equivalent(a, b.vals[j]) {
				groups = 1
			}
			for k, place := range []string{"count(DISTINCT)", "WITH DISTINCT", "grouping", "collect(DISTINCT)"} {
				if got := index(row[1+k]); got != groups {
					b.disagree(place, i, j, got, groups)
				}
			}
			var first int // the row of the lesser value
			switch o := b.order[i][j]; {
			case o.lt == yes && o.gt != yes:
			case o.gt == yes && o.lt != yes:
				first = 1
			default:
				continue
			}
			for k, place := range []string{"ORDER BY", "ORDER BY with LIMIT", "ORDER BY DESC"} {
				if got := index(row[5+k]); got != first {
					b.disagree(place, i, j, got, first)
				}
			}
			two := []expr.Value{a, b.vals[j]}
			for k, place := range []string{"min", "max"} {
				if want := two[(first+k)%2]; row[8+k].Kind() != want.Kind() || row[8+k].String() != want.String() {
					b.disagree(place, i, j, row[8+k], want)
				}
			}
		}
	}
}

// relation is one of the relations a stored place asks for.
type relation func(b *bench, stored, asked int) bool

func isEqual(b *bench, i, j int) bool    { return b.eq[i][j] }
func isLess(b *bench, i, j int) bool     { return b.order[i][j].lt == yes }
func isAtMost(b *bench, i, j int) bool   { return b.order[i][j].le == yes }
func isGreater(b *bench, i, j int) bool  { return b.order[i][j].gt == yes }
func isAtLeast(b *bench, i, j int) bool  { return b.order[i][j].ge == yes }
func isInRange(b *bench, i, j int) bool  { return isAtMost(b, i, j) && isAtLeast(b, i, j) }
func isBetween0(b *bench, i, j int) bool { return isAtMost(b, i, j) && isAtLeast(b, i, zeroAt) }

// zeroAt is the place of the value 0 in the table.
const zeroAt = 0

// stored are the statements that read stored values. Each returns the number i of what it
// finds for the value $v, which has the number $j. Nodes X hold every value, and so do the
// relationships R from a node S to a node E.
var stored = []struct {
	name, text string
	want       relation
}{
	{"WHERE n.p = v", "MATCH (n:X) WHERE n.p = $v RETURN n.i", isEqual},
	{"WHERE v = n.p", "MATCH (n:X) WHERE $v = n.p RETURN n.i", isEqual},
	{"WHERE NOT n.p <> v", "MATCH (n:X) WHERE NOT n.p <> $v RETURN n.i", isEqual},
	{"WHERE n.p IN [v]", "MATCH (n:X) WHERE n.p IN [$v] RETURN n.i", isEqual},
	{"WHERE n.p IN [v, others]", "MATCH (n:X) WHERE n.p IN [$v, 'no', 'none'] RETURN n.i", isEqual},
	{"WHERE n.p = v OR n.p = other", "MATCH (n:X) WHERE n.p = $v OR n.p = 'no' RETURN n.i", isEqual},
	{"property map of a node", "MATCH (n:X {p: $v}) RETURN n.i", isEqual},
	{"property map of a node, value of a row", "UNWIND [$v] AS v MATCH (n:X {p: v}) RETURN n.i", isEqual},
	{"WHERE n.p = the value of a row", "UNWIND [$v] AS v MATCH (n:X) WHERE n.p = v RETURN n.i", isEqual},
	{"WHERE n.p < v", "MATCH (n:X) WHERE n.p < $v RETURN n.i", isLess},
	{"WHERE v > n.p", "MATCH (n:X) WHERE $v > n.p RETURN n.i", isLess},
	{"WHERE n.p <= v", "MATCH (n:X) WHERE n.p <= $v RETURN n.i", isAtMost},
	{"WHERE n.p > v", "MATCH (n:X) WHERE n.p > $v RETURN n.i", isGreater},
	{"WHERE n.p >= v", "MATCH (n:X) WHERE n.p >= $v RETURN n.i", isAtLeast},
	{"WHERE 0 <= n.p <= v", "MATCH (n:X) WHERE 0 <= n.p <= $v RETURN n.i", isBetween0},
	{"value inside an expression, <=", "MATCH (n:X) WHERE [n.p][0] <= $v RETURN n.i", isAtMost},
	{"relationship, =", "MATCH ()-[n:R]->() WHERE n.p = $v RETURN n.i", isEqual},
	{"relationship, <", "MATCH ()-[n:R]->() WHERE n.p < $v RETURN n.i", isLess},
	{"relationship, <=", "MATCH ()-[n:R]->() WHERE n.p <= $v RETURN n.i", isAtMost},
	{"relationship, >", "MATCH ()-[n:R]->() WHERE n.p > $v RETURN n.i", isGreater},
	{"relationship, >=", "MATCH ()-[n:R]->() WHERE n.p >= $v RETURN n.i", isAtLeast},
	{"property map of a relationship", "MATCH ()-[n:R {p: $v}]->() RETURN n.i", isEqual},
	{"property map of a variable length", "MATCH ()-[l:R*1..1 {p: $v}]->() RETURN l[0].i", isEqual},
	{"property map of an end node", "MATCH ()-[n:R]->(:E {p: $v}) RETURN n.i", isEqual},
	{"pattern predicate, node", "MATCH (n:S) WHERE (n)-[:R]->(:E {p: $v}) RETURN n.i", isEqual},
	{"pattern predicate, relationship", "MATCH (n:S) WHERE (n)-[:R {p: $v}]->() RETURN n.i", isEqual},
	{"pattern comprehension", "MATCH (n:S) WHERE size([(n)-[:R {p: $v}]->(m) | m.i]) = 1 RETURN n.i", isEqual},
	{"EXISTS", "MATCH (n:S) WHERE EXISTS { MATCH (n)-[:R]->(m:E) WHERE m.p <= $v } RETURN n.i", isAtMost},
	{"COUNT", "MATCH (n:S) WHERE COUNT { (n)-[:R]->(:E {p: $v}) } = 1 RETURN n.i", isEqual},
	{"join on =", "MATCH (n:X), (m:X {i: $j}) WHERE n.p = m.p RETURN n.i", isEqual},
	{"join of a node and a relationship", "MATCH (n:X) MATCH ()-[r:R {i: $j}]->() WHERE n.p = r.p RETURN n.i", isEqual},
	{"join on <=", "MATCH (n:X), (m:X {i: $j}) WHERE n.p <= m.p RETURN n.i", isAtMost},
	{"join on <", "MATCH (m:E {i: $j}) MATCH (n:X) WHERE n.p < m.p RETURN n.i", isLess},
	{"MERGE of a node", "MERGE (n:X {p: $v}) RETURN n.i", isEqual},
	{"MERGE of a relationship", "MATCH (s:S {i: 0}), (e:E {i: 0}) MERGE (s)-[n:M {p: $v}]->(e) RETURN n.i", isEqual},
}

// fill stores the table.
func (b *bench) fill() {
	b.must(`UNWIND range(0, size($l) - 1) AS i CREATE (:X {i: i, p: $l[i]}), (:S {i: i})-[:R {i: i, p: $l[i]}]->(:E {i: i, p: $l[i]})`, params{"l": b.list})
	b.must(`MATCH (s:S {i: 0}), (e:E {i: 0}) UNWIND range(0, size($l) - 1) AS i CREATE (s)-[:M {i: i, p: $l[i]}]->(e)`, params{"l": b.list})
	b.must(`UNWIND range(1, $n) AS i CREATE (:X {i: -i}), (:S {i: -i})-[:R {i: -i}]->(:E {i: -i})`, params{"n": expr.IntegerValue(filler)})
}

// asked returns the numbers of the values to ask for. In the short layer they are a
// sample, with a DateTime, a Time and a list of them that other values equal: there the
// places have differed (rmp #4025).
func (b *bench) asked() []int {
	all := b.r.Perm(len(b.vals))
	if testfw.Layer() >= testfw.Soak {
		return all
	}
	out := slices.Clone(all[:shortSample])
	for _, prefix := range []string{"datetime(", "time(", "[datetime("} {
		i := slices.IndexFunc(all, func(i int) bool {
			return strings.HasPrefix(table[i], prefix) && slices.ContainsFunc(all, func(j int) bool { return i != j && b.eq[i][j] })
		})
		if !slices.Contains(out, all[i]) {
			out = append(out, all[i])
		}
	}
	return out
}

// found compares the numbers a place found for the value j with the rule.
func (b *bench) found(place string, got []int, want relation, j int) {
	slices.Sort(got)
	for i := range b.vals {
		n := 0
		for k, ok := slices.BinarySearch(got, i); ok && k < len(got) && got[k] == i; k++ {
			n++
		}
		if w := want(b, i, j); w && n != 1 || !w && n != 0 {
			b.disagree(place, i, j, fmt.Sprintf("found %d times", n), w)
		}
	}
}

// indexes are the statements that create the indexes of one kind.
func indexes(kind string) []string {
	out := []string{"CREATE INDEX ix FOR (n:X) ON (n.p)" + kind, "CREATE INDEX ie FOR (n:E) ON (n.p)" + kind}
	if !strings.Contains(kind, "bsi") { // for nodes only
		out = append(out, "CREATE INDEX ir FOR ()-[r:R]-() ON (r.p)"+kind, "CREATE INDEX im FOR ()-[r:M]-() ON (r.p)"+kind)
	}
	return out
}

var indexKinds = map[string]string{"no index": "", "hash index": " ", "btree index": " OPTIONS {indexType: 'btree'}", "bsi index": " OPTIONS {indexType: 'bsi'}"}

// TestStored asks every place that reads stored values, without an index and with each kind.
func TestStored(t *testing.T) {
	b := open(t)
	defer b.summary()
	b.fill()
	n := 0
	for _, kind := range slices.Sorted(maps.Keys(indexKinds)) {
		if kind != "no index" {
			for _, q := range indexes(indexKinds[kind]) {
				b.must(q, nil)
			}
		}
		for _, j := range b.asked() {
			for _, p := range stored {
				for name, e := range map[string]*cypher.Engine{"": b.eng, ", no seeks": b.scan} {
					writes := strings.Contains(p.text, "MERGE")
					if writes && e == b.scan {
						continue
					}
					ask := params{"v": b.vals[j], "j": expr.IntegerValue(j)}
					var rows [][]expr.Value
					var err error
					if writes {
						rows, err = b.inTx(p.text, ask)
					} else {
						rows, err = run(b.in(e), p.text, ask)
					}
					if err != nil {
						t.Fatalf("%s (%s%s), v = %.70s: %v", p.name, kind, name, table[j], err)
					}
					n++
					var got []int
					for _, row := range rows {
						if i := index(row[0]); i >= 0 { // null for what MERGE created
							got = append(got, i)
						}
					}
					b.found(p.name+" ("+kind+name+")", got, p.want, j)
				}
			}
		}
		if kind != "no index" {
			for _, q := range indexes(indexKinds[kind]) {
				b.must("DROP INDEX "+strings.Fields(q)[2], nil)
			}
		}
	}
	t.Logf("%d statements", n)
}

// TestUnique inserts two values under a UNIQUE constraint: it refuses the second exactly
// when they are equal, and two NaN, which it holds to be one value.
func TestUnique(t *testing.T) {
	b := open(t)
	defer b.summary()
	b.must("CREATE CONSTRAINT u FOR (n:U) REQUIRE n.p IS UNIQUE", nil)
	for _, i := range b.asked() {
		for j := range b.vals {
			_, err := b.inTx("CREATE (:U {p: $a}) CREATE (:U {p: $b})", params{"a": b.vals[i], "b": b.vals[j]})
			if err != nil && !errors.Is(err, exec.ErrConstraintViolation) {
				t.Fatal(err)
			}
			if want := equivalent(b.vals[i], b.vals[j]); (err != nil) != want {
				b.disagree("UNIQUE", i, j, fmt.Sprintf("refused: %t", err != nil), want)
			}
		}
	}
}

// TestStoreQuery compares the predicates of graph/query, without and with an index.
func TestStoreQuery(t *testing.T) {
	b := open(t)
	defer b.summary()
	b.fill()
	number := map[uint64]int{}
	for _, row := range b.must("MATCH (n:X) WHERE n.i >= 0 RETURN id(n), n.i", nil) {
		number[uint64(index(row[0]))] = index(row[1])
	}
	g := b.s.Graph()
	for _, kind := range []string{"no index", "btree index"} {
		if kind != "no index" {
			b.must(indexes(indexKinds[kind])[0], nil)
		}
		b.storeQuery(g, kind, number)
	}
}

func (b *bench) storeQuery(g *paged.Graph[string, float64], kind string, number map[uint64]int) {
	snap := g.BeginRead()
	defer g.EndRead(snap)
	view, ok := g.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok {
		b.t.Fatal("the snapshot has no paged view")
	}
	ids := make([]graph.NodeID, len(b.vals))
	for id, i := range number {
		ids[i] = graph.NodeID(id)
	}
	for _, j := range b.asked() {
		props, err := view.NodePropertiesOf(b.ctx, ids[j])
		if err != nil {
			b.t.Fatal(err)
		}
		v := props["p"]
		for _, p := range []struct {
			name string
			pred query.Predicate[string, float64]
			want relation
		}{
			{"query.WithProperty", query.WithProperty[string, float64]("p", v), isEqual},
			{"query.WithRange [v, v]", query.WithRange[string, float64]("p", v, v), isInRange},
		} {
			if !scalar(b.vals[j]) && p.name != "query.WithProperty" {
				continue // WithRange orders numbers, strings and temporal values only
			}
			m, err := query.NewStore(g).Match(b.ctx)
			if err != nil {
				b.t.Fatal(err)
			}
			m.Vertex(b.ctx, query.WithLabel[string, float64]("X"), p.pred)
			var got []int
			for id := range m.NodeIDs() {
				got = append(got, number[id])
			}
			if err := m.Err(); err != nil {
				b.t.Fatal(err)
			}
			m.Close()
			b.found(p.name+" ("+kind+")", got, p.want, j)
		}
	}
}

// scalar reports whether query.WithRange orders values of the kind of v.
func scalar(v expr.Value) bool {
	switch v.Kind() {
	case expr.KindList, expr.KindBool, expr.KindDuration, expr.KindPoint:
		return false
	}
	return true
}
