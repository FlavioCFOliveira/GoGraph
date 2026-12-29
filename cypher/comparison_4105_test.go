package cypher_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// val4105 is a value as text and as the rule reads it: a kind, and a place among the
// values of its kind.
type val4105 struct {
	text, kind string
	rank       float64
	list       []val4105
}

// scalars4105 holds every kind of value, most of them twice. n, m, r and p are the
// variables of [entities4105].
var scalars4105 = []val4105{
	{text: "null", kind: "null"},
	{text: "0.0/0.0", kind: "NaN"},
	{text: "1", kind: "number", rank: 1},
	{text: "1.0", kind: "number", rank: 1},
	{text: "2.5", kind: "number", rank: 2.5},
	{text: "'a'", kind: "string", rank: 1},
	{text: "'b'", kind: "string", rank: 2},
	{text: "false", kind: "boolean", rank: 1},
	{text: "true", kind: "boolean", rank: 2},
	{text: "date('2020-01-01')", kind: "date", rank: 1},
	{text: "date('2021-01-01')", kind: "date", rank: 2},
	{text: "localtime('10:00')", kind: "localtime", rank: 1},
	{text: "localtime('11:00')", kind: "localtime", rank: 2},
	{text: "time('11:00+01:00')", kind: "time", rank: 1},
	{text: "time('10:30Z')", kind: "time", rank: 2},
	{text: "localdatetime('2020-01-01T10:00')", kind: "localdatetime", rank: 1},
	{text: "localdatetime('2020-01-01T11:00')", kind: "localdatetime", rank: 2},
	{text: "datetime('2020-01-01T11:00+01:00')", kind: "datetime", rank: 1},
	{text: "datetime('2020-01-01T10:30Z')", kind: "datetime", rank: 2},
	{text: "duration('P1D')", kind: "duration", rank: 1},
	{text: "duration('PT24H')", kind: "duration", rank: 2},
	{text: "duration('P2D')", kind: "duration", rank: 3},
	{text: "point({x: 1, y: 2})", kind: "point", rank: 1},
	{text: "point({x: 2, y: 2})", kind: "point", rank: 2},
	{text: "{a: 1}", kind: "map", rank: 1},
	{text: "{a: 2}", kind: "map", rank: 2},
	{text: "n", kind: "node", rank: 1},
	{text: "m", kind: "node", rank: 2},
	{text: "r", kind: "relationship", rank: 1},
	{text: "p", kind: "path", rank: 1},
}

const entities4105 = "MATCH p = (n:N)-[r:R]->(m:M) "

func list4105(elems ...val4105) val4105 {
	texts := make([]string, len(elems))
	for i, e := range elems {
		texts[i] = e.text
	}
	return val4105{text: "[" + strings.Join(texts, ", ") + "]", kind: "list", list: elems}
}

// has reports whether v is of one of kinds, or holds such a value.
func (v val4105) has(kinds ...string) bool {
	return slices.Contains(kinds, v.kind) || slices.ContainsFunc(v.list, func(e val4105) bool { return e.has(kinds...) })
}

// order4105 returns how a stands to b: "<", "=", ">", "never" when every comparison is
// false, "unknown" when every one is null.
func order4105(a, b val4105) string {
	byRank := func(x, y float64) string {
		switch {
		case x < y:
			return "<"
		case x > y:
			return ">"
		}
		return "="
	}
	number := func(v val4105) bool { return v.kind == "NaN" || v.kind == "number" }
	switch {
	case a.kind == "null" || b.kind == "null":
		return "unknown"
	case number(a) && number(b) && (a.kind == "NaN" || b.kind == "NaN"):
		return "never"
	case a.kind != b.kind:
		return "unknown"
	case a.kind == "list":
		for i := range min(len(a.list), len(b.list)) {
			if o := order4105(a.list[i], b.list[i]); o != "=" {
				return o
			}
		}
		return byRank(float64(len(a.list)), float64(len(b.list)))
	case slices.Contains([]string{"duration", "point", "map", "node", "relationship", "path"}, a.kind) && a.rank != b.rank:
		return "unknown"
	}
	return byRank(a.rank, b.rank)
}

var ops4105 = []string{"<", "<=", ">", ">="}

// want4105 is the value of `a op b`.
func want4105(a val4105, op string, b val4105) string {
	switch a.kind {
	case "point", "map", "node", "relationship", "path":
		return "null"
	case "duration":
		if op == "<" || op == ">" {
			return "null"
		}
	}
	switch o := order4105(a, b); o {
	case "unknown":
		return "null"
	case "never":
		return "false"
	case "=":
		return fmt.Sprint(op == "<=" || op == ">=")
	default:
		return fmt.Sprint(op[:1] == o)
	}
}

// values4105 returns every scalar, and lists that hold each at each place, others of
// random elements, and lists of lists.
func values4105(r *rand.Rand) []val4105 {
	one, two := scalars4105[2], scalars4105[4]
	vs := append(slices.Clone(scalars4105), list4105(), list4105(one), list4105(one, one), list4105(one, one, two))
	for _, s := range scalars4105 {
		vs = append(vs, list4105(s, one), list4105(one, s, two))
	}
	for range testfw.AtLeast(r, 20) {
		elems := make([]val4105, r.IntN(4))
		for i := range elems {
			elems[i] = testfw.Pick(r, vs)
		}
		vs = append(vs, list4105(elems...))
	}
	return vs
}

// pairs4105 collects the answers of one form of evaluation and compares them.
type pairs4105 struct {
	t    *testing.T
	seen map[string]int // pairs by their right answer
	bad  int
}

func (p *pairs4105) check(form string, a val4105, op string, b val4105, got string) {
	p.t.Helper()
	want := want4105(a, op, b)
	p.seen[want]++
	if got != want {
		p.bad++
		if p.bad <= 20 {
			p.t.Errorf("%s: %s %s %s is %s, want %s", form, a.text, op, b.text, got, want)
		}
	}
}

// checkFilter compares the pairs that a filter kept with the ones it has to keep: those
// where the comparison is keep.
func (p *pairs4105) checkFilter(form, op string, as, bs []val4105, keep string, kept map[[2]int64]bool) {
	p.t.Helper()
	for i, a := range as {
		for j, b := range bs {
			want := want4105(a, op, b)
			p.seen[want]++
			if kept[[2]int64{int64(i), int64(j)}] != (want == keep) {
				p.bad++
				if p.bad <= 20 {
					p.t.Errorf("%s: %s %s %s, want %s, and rows where it is %s hold it: %t", form, a.text, op, b.text, want, keep, want != keep)
				}
			}
		}
	}
}

// query4105 calls each with every row of q.
func query4105(t *testing.T, e *cypher.Engine, q string, params map[string]expr.Value, each func(*cypher.Result)) {
	t.Helper()
	res, err := e.RunInTx(t.Context(), q, params)
	if err != nil {
		t.Fatalf("%.300s: %v", q, err)
	}
	for res.Next() {
		each(res)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%.300s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
}

func int4105(t *testing.T, res *cypher.Result, i int) int64 {
	t.Helper()
	v, ok := res.ValueAt(i).(expr.IntegerValue)
	if !ok {
		t.Fatalf("column %d holds %v", i, res.ValueAt(i))
	}
	return int64(v)
}

// kept4105 returns the pairs of numbers that q returns; a negative one is of a row that
// only fills an index.
func kept4105(t *testing.T, e *cypher.Engine, q string) map[[2]int64]bool {
	t.Helper()
	kept := map[[2]int64]bool{}
	query4105(t, e, q, nil, func(res *cypher.Result) {
		kept[[2]int64{int4105(t, res, 0), int4105(t, res, 1)}] = true
	})
	return kept
}

// TestOrderOfEveryPairOfKinds pins <, <=, > and >= over every pair of kinds, alone and in
// lists, in every form of evaluation (rmp #4105). A list read on after a pair with null
// or without an order, and two durations compared by their components.
func TestOrderOfEveryPairOfKinds(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	vs := values4105(env.Rand())
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	none := func(*cypher.Result) {}
	query4105(t, e, "CREATE (:N)-[:R]->(:M)", nil, none)
	p := &pairs4105{t: t, seen: map[string]int{}}

	texts := make([]string, len(vs))
	for i, v := range vs {
		texts[i] = v.text
	}
	with := entities4105 + "WITH [" + strings.Join(texts, ", ") + "] AS vs "
	rows := with + "UNWIND range(0, size(vs) - 1) AS i UNWIND range(0, size(vs) - 1) AS j WITH vs, i, j "
	query4105(t, e, rows+"RETURN i, j, vs[i] < vs[j] AS a, vs[i] <= vs[j] AS b, vs[i] > vs[j] AS c, vs[i] >= vs[j] AS d", nil, func(res *cypher.Result) {
		a, b := vs[int4105(t, res, 0)], vs[int4105(t, res, 1)]
		for k, op := range ops4105 {
			p.check("projection", a, op, b, res.ValueAt(2+k).String())
		}
	})
	for _, op := range ops4105 {
		cmp := "vs[i] " + op + " vs[j]"
		p.checkFilter("WHERE", op, vs, vs, "true", kept4105(t, e, rows+"WHERE "+cmp+" RETURN i, j"))
		p.checkFilter("WHERE NOT", op, vs, vs, "false", kept4105(t, e, rows+"WHERE NOT "+cmp+" RETURN i, j"))
		p.checkFilter("comprehension", op, vs, vs, "true", kept4105(t, e, with+
			"UNWIND range(0, size(vs) - 1) AS i UNWIND [j IN range(0, size(vs) - 1) WHERE "+cmp+"] AS j RETURN i, j"))
	}
	// Written out, where the planner can compute the value.
	for range testfw.AtLeast(env.Rand(), 100) {
		a, op, b := testfw.Pick(env.Rand(), vs), testfw.Pick(env.Rand(), ops4105), testfw.Pick(env.Rand(), vs)
		query4105(t, e, entities4105+"RETURN "+a.text+" "+op+" "+b.text+" AS x, [1, "+a.text+"] "+op+" [1, "+b.text+"] AS y", nil, func(res *cypher.Result) {
			p.check("literals", a, op, b, res.ValueAt(0).String())
			p.check("literals", list4105(a), op, list4105(b), res.ValueAt(1).String())
		})
	}

	// Stored values, without an index and with one.
	var stored []val4105
	for _, v := range vs {
		if v.kind == "null" || v.has("map", "node", "relationship", "path") ||
			slices.ContainsFunc(v.list, func(e val4105) bool { return e.has("null", "list") }) {
			continue
		}
		query4105(t, e, fmt.Sprintf("CREATE (:X:Z {i: %[1]d, v: %[2]s})-[:P {i: %[1]d, v: %[2]s}]->(:Y {i: %[1]d, v: %[2]s})", len(stored), v.text), nil, none)
		stored = append(stored, v)
	}
	query4105(t, e, "UNWIND range(1, 150) AS i CREATE (:X {i: -1, v: 'c' + i}), (:X {i: -1, v: i + 10})", nil, none)
	storedForms := func(index string) {
		t.Helper()
		for _, op := range ops4105 {
			for not, keep := range map[string]string{"": "true", "NOT": "false"} {
				p.checkFilter("two nodes"+index, op, stored, stored, keep, kept4105(t, e,
					"MATCH (x:Z), (y:Y) WHERE "+not+" x.v "+op+" y.v RETURN x.i, y.i"))
				p.checkFilter("relationship and node"+index, op, stored, stored, keep, kept4105(t, e,
					"MATCH ()-[x:P]->() MATCH (y:Y) WHERE "+not+" x.v "+op+" y.v RETURN x.i, y.i"))
				p.checkFilter("subquery"+index, op, stored, stored, keep, kept4105(t, e,
					"MATCH (y:Y) UNWIND COLLECT { MATCH (x:Z) WHERE "+not+" x.v "+op+" y.v RETURN x.i } AS x RETURN x, y.i"))
				for range testfw.AtLeast(env.Rand(), 5) {
					i := env.Rand().IntN(len(stored))
					one, left, right := stored[i:i+1], map[[2]int64]bool{}, map[[2]int64]bool{}
					query4105(t, e, "MATCH (x:X) WHERE "+not+" x.v "+op+" "+one[0].text+" RETURN x.i", nil, func(res *cypher.Result) {
						left[[2]int64{int4105(t, res, 0), 0}] = true
					})
					query4105(t, e, "MATCH (x:X) WHERE "+not+" "+one[0].text+" "+op+" x.v RETURN x.i", nil, func(res *cypher.Result) {
						right[[2]int64{0, int4105(t, res, 0)}] = true
					})
					p.checkFilter("node and literal"+index, op, stored, one, keep, left)
					p.checkFilter("literal and node"+index, op, one, stored, keep, right)
				}
			}
		}
	}
	storedForms("")
	for _, l := range []string{"X", "Y", "Z"} {
		query4105(t, e, "CREATE INDEX "+l+"_b FOR (n:"+l+") ON (n.v) OPTIONS {indexType: 'btree'}", nil, none)
	}
	plan, err := e.Explain("MATCH (x:X) WHERE x.v < 'b' RETURN x.i", nil)
	if err != nil || !strings.Contains(plan, "Index") {
		t.Errorf("no seek of the index: %v\n%s", err, plan)
	}
	storedForms(" with an index")

	if p.bad > 20 {
		t.Errorf("and %d wrong answers more", p.bad-20)
	}
	for _, v := range []string{"true", "false", "null"} {
		if p.seen[v] < 10000 {
			t.Errorf("%d pairs whose answer is %s: too few to prove it", p.seen[v], v)
		}
	}
	t.Logf("%d values, %d stored, answers %v", len(vs), len(stored), p.seen)
}

// TestOrderOfListsAndDurations pins the statements of rmp #4105 and those beside them.
func TestOrderOfListsAndDurations(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct{ query, want string }{
		{"RETURN [null, 1] < [1, 3], [1, 5] < ['a', 3], NOT [1, 5] < ['a', 3], ['a', 5] > [1, 9]", "null null null null"},
		// TCK Comparison2 [4].
		{"RETURN [1, 0] >= [1], [1, null] >= [1], [1, 2] >= [1, null], [1, 'a'] >= [1, null], [1, 2] >= [3, null]", "true true null null false"},
		{"RETURN [0.0/0.0, null] < [1, 1], [null, 0.0/0.0] < [1, 1], [1, 'a'] < [1], [1] < [1, 'a']", "false null false true"},
		{"WITH duration('P1D') AS a, duration('P2D') AS b RETURN a < b, a <= b, a > b, a >= b, a = b, a <> b", "null null null null false true"},
		{"WITH duration('P1D') AS a RETURN a < a, a <= a, a > a, a >= a, a = a", "null true null true true"},
		{"WITH duration('P1D') AS a, duration('P2D') AS b RETURN [a] < [b], [a, 1] < [a, 2], [a] <= [a], [{k: a}, 1] < [{k: a}, 2]", "null true true true"},
		// Their total order.
		{"UNWIND [duration('P2D'), duration('P1D')] AS d WITH d ORDER BY d RETURN collect(d)", `[P1D, P2D]`},
		{"UNWIND [duration('P2D'), duration('P1D')] AS d RETURN min(d), max(d)", "P1D P2D"},
		{"UNWIND [[1, 5], [null, 1], [1, 'a']] AS l WITH l ORDER BY l RETURN collect(l)", `[[1, "a"], [1, 5], [null, 1]]`},
	} {
		if got, err := rows4100(t, e, tc.query, nil); err != nil || got != tc.want {
			t.Errorf("%s = %s, %v, want %s", tc.query, got, err, tc.want)
		}
	}
}
