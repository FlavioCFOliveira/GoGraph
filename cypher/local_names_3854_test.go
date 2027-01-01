package cypher

// local_names_3854_test.go — a name that an expression or a subquery binds is local to
// it (rmp #3854). The tests cross the constructs that bind one with the clauses they
// can stand in: a sibling may bind the same name, a projection may name its column
// after it, and a construct that iterates may hide a variable of the row.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// binder is an expression that binds the name written VAR. On the ring of
// linearEngine, with n bound to the node of k = 3, its value is want.
type binder struct{ name, text, want string }

func (b binder) with(v string) string { return strings.ReplaceAll(b.text, "VAR", v) }

// patternBinders match a pattern: a variable of the row named as they are would be
// the bound end of it.
var patternBinders = []binder{
	{"comprehension", `[(n)-->(VAR) | VAR.k]`, `[4]`},
	{"comprehension of an incoming hop", `[(n)<--(VAR) WHERE VAR.k < 3 | VAR.k]`, `[2]`},
	{"comprehension of a relationship", `[(n)-[VAR:T]->() | VAR.w]`, `[3]`},
	{"comprehension of relationships", `[(n)-[VAR:T*2..2]->() | size(VAR)]`, `[2]`},
	{"comprehension of a path", `[VAR = (n)-->()-->() | length(VAR)]`, `[2]`},
	{"comprehension in a comprehension", `[(n)-->(VAR) | [(VAR)-->(q) | q.k]]`, `[[5]]`},
	{"comprehension in an expression", `[(n)<--(VAR) | VAR.k] + [0]`, `[2, 0]`},
	{"size of a comprehension", `size([(n)-->(VAR) | VAR.k])`, `1`},
	{"EXISTS", `EXISTS { MATCH (n)<--(VAR) WHERE VAR.k = 2 }`, `true`},
	{"EXISTS of a pattern", `EXISTS { (n)-[VAR:T]->() }`, `true`},
	{"COUNT", `COUNT { MATCH (n)<--(VAR) WHERE VAR.k = 2 }`, `1`},
	{"COUNT of a pattern", `COUNT { (n)-->(VAR:N) }`, `1`},
	{"COLLECT", `COLLECT { MATCH (n)<--(VAR) RETURN VAR.k }`, `[2]`},
}

// iteratingBinders bind an element of a list: they may hide a variable of the row.
var iteratingBinders = []binder{
	{"list comprehension", `[VAR IN [1, 2] WHERE VAR > 0 | VAR * 10]`, `[10, 20]`},
	{"list comprehension in itself", `[VAR IN [1, 2] | [VAR IN [VAR, 5] | VAR + 1]]`, `[[2, 6], [3, 6]]`},
	{"comprehension in a list comprehension", `[VAR IN [1, 2] | VAR + size([(n)-->(q) | q.k])]`, `[2, 3]`},
	{"reduce over", `reduce(acc = 0, VAR IN [1, 2] | acc + VAR)`, `3`},
	{"reduce into", `reduce(VAR = 0, el IN [1, 2] | VAR + el)`, `3`},
	{"all", `all(VAR IN [1, 2] WHERE VAR > 0)`, `true`},
	{"any", `any(VAR IN [1, 2] WHERE VAR = 2)`, `true`},
	{"none", `none(VAR IN [1, 2] WHERE VAR = 3)`, `true`},
	{"single", `single(VAR IN [1, 2] WHERE VAR = 2)`, `true`},
}

func allBinders() []binder { return append(append([]binder{}, patternBinders...), iteratingBinders...) }

// binderClause is a statement around two binders.
type binderClause struct {
	name string
	// text holds A and B, the binders, and WA and WB, their values.
	text string
	// want is the row the statement returns.
	want string
}

// binderClauses are read statements. The ones that compare the binders with their
// values put them inside a larger expression, where they take another way through the
// translator than as a whole item.
var binderClauses = []binderClause{
	{"RETURN", `MATCH (n:N {k: 3}) RETURN $A AS a, $B AS b, n.k`, `$WA|$WB|3|`},
	{"RETURN of one item", `MATCH (n:N {k: 3}) RETURN [$A, $B] AS l, n.k`, `[$WA, $WB]|3|`},
	{"RETURN DISTINCT", `MATCH (n:N {k: 3}) RETURN DISTINCT $A AS a, $B AS b`, `$WA|$WB|`},
	{"WITH", `MATCH (n:N {k: 3}) WITH $A AS a, $B AS b, n RETURN a, b, n.k`, `$WA|$WB|3|`},
	{"WITH then the same name", `MATCH (n:N {k: 3}) WITH $A AS a, $B AS b, n MATCH (n)-->(m) RETURN a, b, m.k`, `$WA|$WB|4|`},
	{"aggregation", `MATCH (n:N {k: 3}) RETURN collect($A) AS a, collect($B) AS b`, `[$WA]|[$WB]|`},
	{"grouping key", `MATCH (n:N {k: 3}) RETURN $A AS a, $B AS b, count(*) AS c`, `$WA|$WB|1|`},
	{"grouping key without an alias", `MATCH (n:N {k: 3}) RETURN $A, [$B], count(*)`, `$WA|[$WB]|1|`},
	{"WHERE", `MATCH (n:N {k: 3}) WHERE $A = $WA AND $B = $WB RETURN n.k`, `3|`},
	{"WHERE of a WITH", `MATCH (n:N {k: 3}) WITH n WHERE $A = $WA AND $B = $WB RETURN n.k`, `3|`},
	{"ORDER BY", `MATCH (n:N) WHERE n.k = 3 RETURN n.k ORDER BY $A, $B`, `3|`},
	{"CASE", `MATCH (n:N {k: 3}) RETURN CASE WHEN $A = $WA THEN $B ELSE 'no' END AS a`, `$WB|`},
	{"UNWIND", `MATCH (n:N {k: 3}) UNWIND [[$A, $B]] AS l RETURN l`, `[$WA, $WB]|`},
	{"later MATCH", `MATCH (n:N {k: 3}) MATCH (o:N) WHERE o.k = 0 AND $A = $WA AND $B = $WB RETURN o.k`, `0|`},
	{"OPTIONAL MATCH", `MATCH (n:N {k: 3}) OPTIONAL MATCH (n)-->(o) WHERE $A = $WA AND $B = $WB RETURN o.k`, `4|`},
	{"CALL", `MATCH (n:N {k: 3}) CALL { WITH n RETURN $A AS a, $B AS b } RETURN a, b, n.k`, `$WA|$WB|3|`},
	{"two CALLs", `MATCH (n:N {k: 3}) CALL { WITH n RETURN $A AS a } CALL { WITH n RETURN $B AS b } RETURN a, b, n.k`, `$WA|$WB|3|`},
	{"UNION", `MATCH (n:N {k: 3}) RETURN [$A] AS a UNION ALL MATCH (n:N {k: 3}) RETURN [$B] AS a`, ""},
}

// binderWrites are statements that write the binders' verdicts to one node (:C).
var binderWrites = []binderClause{
	{name: "CREATE", text: `MATCH (n:N {k: 3}) CREATE (:C {a: $A = $WA, b: $B = $WB})`},
	{name: "MERGE", text: `MATCH (n:N {k: 3}) MERGE (c:C {a: $A = $WA}) ON CREATE SET c.b = ($B = $WB)`},
	{name: "SET", text: `MATCH (n:N {k: 3}) CREATE (c:C) SET c.a = ($A = $WA), c.b = ($B = $WB)`},
	{name: "SET of a map", text: `MATCH (n:N {k: 3}) CREATE (c:C) SET c += {a: $A = $WA, b: $B = $WB}`},
	{name: "FOREACH", text: `MATCH (n:N {k: 3}) FOREACH (i IN [1] | CREATE (:C {a: $A = $WA, b: $B = $WB}))`},
	{name: "CALL that writes", text: `MATCH (n:N {k: 3}) CALL { WITH n CREATE (c:C {a: $A = $WA, b: $B = $WB}) }`},
}

func (c binderClause) fill(text string, a, b binder, va, vb string) string {
	return strings.NewReplacer("$WA", a.want, "$WB", b.want, "$A", a.with(va), "$B", b.with(vb)).Replace(text)
}

// TestLocalNames_Siblings puts pairs of binders in every clause, both binding the name
// m: every pair in the soak layer, and a random fourth of them in the short one, in
// which every binder still stands first and second in every clause.
func TestLocalNames_Siblings(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	e := linearEngine(t)
	every := 4
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	taken := func(clause, i, j int) bool { return (clause+i+j)%every == 0 }
	first := env.Rand().IntN(every)
	for k, c := range binderClauses {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for i, a := range allBinders() {
				for j, b := range allBinders() {
					if !taken(first+k, i, j) {
						continue
					}
					want := c.fill(c.want, a, b, "m", "m")
					if want == "" { // UNION: two rows, in the order of the helper
						want = fmt.Sprintf("[%s]|\n[%s]|", min(a.want, b.want), max(a.want, b.want))
					}
					checkLocal(t, e, a.name+" beside "+b.name, c.fill(c.text, a, b, "m", "m"), want)
				}
			}
		})
	}
	for k, c := range binderWrites {
		t.Run(c.name, func(t *testing.T) {
			for i, a := range allBinders() {
				for j, b := range allBinders() {
					if !taken(first+k, i, j) {
						continue
					}
					query := c.fill(c.text, a, b, "m", "m")
					runWrite(t, e, query)
					checkLocal(t, e, a.name+" beside "+b.name+": "+query, `MATCH (c:C) RETURN c.a, c.b`, `true|true|`)
					runWrite(t, e, `MATCH (c:C) DELETE c`)
				}
			}
		})
	}
}

// checkLocal reports a statement that fails or whose rows are not want.
func checkLocal(t *testing.T, e *Engine, what, query, want string) {
	t.Helper()
	got, err := localRows(t, e, query)
	if err != nil {
		t.Errorf("%s: %s\n error %v\nwant %s", what, query, err, want)
	} else if got != want {
		t.Errorf("%s: %s\n got %s\nwant %s", what, query, got, want)
	}
}

// localRows is [reuseRows] for a statement that may fail: one wrong cell of the table
// must not hide the others.
func localRows(t *testing.T, e *Engine, query string) (rows string, err error) {
	t.Helper()
	res, err := e.Run(t.Context(), query, nil)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, res.Close()) }()
	var out []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		out = append(out, b.String())
	}
	slices.Sort(out)
	return strings.Join(out, "\n"), res.Err()
}

// TestLocalNames_Columns names the column of the first binder after the name the second
// one binds, and after a variable the second one reads: neither may see the column.
func TestLocalNames_Columns(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, a := range allBinders() {
		for _, b := range allBinders() {
			for _, c := range []binderClause{
				{text: `MATCH (n:N {k: 3}) RETURN $A AS m, $B AS b`, want: `$WA|$WB|`},
				{text: `MATCH (n:N {k: 3}) RETURN $A AS n, $B AS b`, want: `$WA|$WB|`},
				{text: `MATCH (n:N {k: 3}) WITH $A AS m, $B AS n RETURN m, n`, want: `$WA|$WB|`},
				{text: `MATCH (n:N {k: 3}) WITH $A AS n, $B AS m, n AS o RETURN n, m, o.k`, want: `$WA|$WB|3|`},
				{text: `MATCH (n:N {k: 3}) RETURN $A AS n, n.k AS k, count($B) AS c`, want: `$WA|3|1|`},
			} {
				checkLocal(t, e, a.name+" beside "+b.name, c.fill(c.text, a, b, "m", "m"), c.fill(c.want, a, b, "m", "m"))
			}
		}
	}
}

// TestLocalNames_Shadowing gives the iterating binders the name of a variable of the
// row, which must be what it was beside them and after them.
func TestLocalNames_Shadowing(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, a := range iteratingBinders {
		for _, b := range iteratingBinders {
			for _, c := range []binderClause{
				{text: `MATCH (n:N {k: 3}) WITH n, 7 AS v RETURN $A AS a, $B AS b, v`, want: `$WA|$WB|7|`},
				{text: `MATCH (n:N {k: 3})-->(v) RETURN $A AS a, v.k, $B AS b`, want: `$WA|4|$WB|`},
				{text: `MATCH (n:N {k: 3})-->(v) WITH $A AS a, v, $B AS b MATCH (v)-->(o) RETURN a, b, o.k`, want: `$WA|$WB|5|`},
				{text: `MATCH (n:N {k: 3})-->(v) WHERE $A = $WA AND v.k = 4 AND $B = $WB RETURN v.k`, want: `4|`},
				{text: `MATCH (n:N {k: 3})-[v:T]->() RETURN $A AS a, v.w, $B AS b ORDER BY v.w`, want: `$WA|3|$WB|`},
			} {
				checkLocal(t, e, a.name+" beside "+b.name, c.fill(c.text, a, b, "v", "v"), c.fill(c.want, a, b, "v", "v"))
			}
		}
	}
}

// TestLocalNames_BoundEnds gives the pattern binders the name of a variable of the row:
// it is then the bound end of the pattern, for both of two siblings.
func TestLocalNames_BoundEnds(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	const out, in = `(n)-->(m)`, `(n)<--(m)`
	for _, c := range []struct{ name, form, hit, miss string }{
		{"comprehension", `[%s | m.k]`, `[4]`, `[]`},
		{"comprehension in an expression", `[%s | m.k] + [0]`, `[4, 0]`, `[0]`},
		{"size", `size([%s | m.k])`, `1`, `0`},
		{"EXISTS", `EXISTS { MATCH %s }`, `true`, `false`},
		{"COUNT", `COUNT { %s }`, `1`, `0`},
		{"COLLECT", `COLLECT { MATCH %s RETURN m.k }`, `[4]`, `[]`},
	} {
		a, b := fmt.Sprintf(c.form, out), fmt.Sprintf(c.form, in)
		checkLocal(t, e, c.name, `MATCH (n:N {k: 3})-->(m) RETURN `+a+` AS a, `+b+` AS b, m.k`, c.hit+`|`+c.miss+`|4|`)
		checkLocal(t, e, c.name, `MATCH (n:N {k: 3})-->(m) RETURN `+b+` AS b, `+a+` AS a, m.k`, c.miss+`|`+c.hit+`|4|`)
		checkLocal(t, e, c.name, `MATCH (n:N {k: 3})-->(m) WHERE `+a+` = `+c.hit+` AND `+b+` = `+c.miss+` RETURN m.k`, `4|`)
	}
}

// TestLocalNames_Nested puts an iterating binder inside constructs that bind the same
// name: it hides their variable, which is intact beside it.
func TestLocalNames_Nested(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, b := range iteratingBinders {
		for _, c := range []binderClause{
			{text: `MATCH (n:N {k: 3}) RETURN [m IN [1, 2] | [$B, m]] AS l`, want: `[[$WB, 1], [$WB, 2]]|`},
			{text: `MATCH (n:N {k: 3}) RETURN [(n)-->(m) | [$B, m.k]] AS l`, want: `[[$WB, 4]]|`},
			{text: `MATCH (n:N {k: 3}) RETURN [(n)-->(m) WHERE $B = $WB AND m.k = 4 | m.k] AS l`, want: `[4]|`},
			{text: `MATCH (n:N {k: 3}) RETURN COLLECT { MATCH (n)-->(m) RETURN [$B, m.k] } AS l`, want: `[[$WB, 4]]|`},
			{text: `MATCH (n:N {k: 3}) WHERE EXISTS { MATCH (n)-->(m) WHERE $B = $WB AND m.k = 4 } RETURN n.k`, want: `3|`},
			{text: `MATCH (n:N {k: 3}) RETURN COUNT { MATCH (n)-->(m) WHERE $B = $WB AND m.k = 4 } AS c`, want: `1|`},
			{text: `MATCH (n:N {k: 3}) CALL { WITH n MATCH (n)-->(m) RETURN $B AS b, m.k AS k } RETURN b, k`, want: `$WB|4|`},
		} {
			checkLocal(t, e, b.name, c.fill(c.text, b, b, "m", "m"), c.fill(c.want, b, b, "m", "m"))
		}
	}
}

// TestLocalNames_Clauses reuses the names that the bodies of FOREACH and CALL bind.
func TestLocalNames_Clauses(t *testing.T) {
	testfw.Begin(t).Parallel()
	const read = `MATCH (c:C) RETURN c.k, c.v`
	for _, c := range []struct{ write, want string }{
		{`MATCH (n:N {k: 3}) FOREACH (m IN [1, 2] | CREATE (:C {k: m})) FOREACH (m IN [3] | CREATE (:C {k: m, v: n.k}))`, "1|null|\n2|null|\n3|3|"},
		{`MATCH (n:N {k: 3}) FOREACH (m IN [1] | FOREACH (o IN [m, 5] | CREATE (:C {k: o, v: m})))`, "1|1|\n5|1|"},
		{`MATCH (n:N {k: 3}) FOREACH (i IN [1] | CREATE (m:C {k: i})) FOREACH (i IN [2] | CREATE (m:C {k: i})) CREATE (m:C {k: n.k, v: 7})`, "1|null|\n2|null|\n3|7|"},
		{`MATCH (n:N {k: 3}) CALL { WITH n MATCH (n)-->(m) RETURN m.k AS a } CALL { WITH n MATCH (n)<--(m) RETURN m.k AS b } MATCH (n)-->(m) CREATE (:C {k: a * 10 + b, v: m.k})`, "42|4|"},
		{`MATCH (n:N {k: 3}) CALL { WITH n CREATE (m:C {k: n.k}) } CALL { WITH n CREATE (m:C {k: n.k + 1}) } CREATE (m:C {k: 9})`, "3|null|\n4|null|\n9|null|"},
	} {
		e := linearEngine(t)
		if _, err := localRowsOfWrite(t, e, c.write); err != nil {
			t.Errorf("%s: %v", c.write, err)
			continue
		}
		checkLocal(t, e, c.write, read, c.want)
	}
}

// localRowsOfWrite runs a writing statement that returns nothing.
func localRowsOfWrite(t *testing.T, e *Engine, query string) (string, error) {
	t.Helper()
	res, err := e.RunInTx(t.Context(), query, nil)
	if err != nil {
		return "", err
	}
	for res.Next() {
		continue
	}
	return "", errors.Join(res.Err(), res.Close())
}

// TestLocalNames_PathValue compares the path a comprehension binds where the
// evaluator answers it, inside UNWIND, with the one it binds as an item of RETURN,
// where it is a subplan: every node and relationship, with their properties.
func TestLocalNames_PathValue(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	runWrite(t, e, `MATCH (n:N {k: 3}) CREATE (n)-[:S {w: 9}]->(n)`)
	const parts = `[length(p), [x IN nodes(p) | x.k], [x IN relationships(p) | [type(x), x.w, startNode(x).k]]]`
	for _, c := range []struct{ match, pattern, want string }{
		{`MATCH (n:N {k: 3})`, `(n)-->(:N {k: 4})`, `[[1, [3, 4], [["T", 3, 3]]]]`},
		{`MATCH (n:N {k: 3})`, `(n)<-[:T]-(m)`, `[[1, [3, 2], [["T", 2, 2]]]]`},
		{`MATCH (n:N {k: 3})`, `(n)-[:S]-()`, `[[1, [3, 3], [["S", 9, 3]]]]`},
		{`MATCH (n:N {k: 3})`, `(n)-[:T*0..2]->(m)`, ``},
		{`MATCH (n:N {k: 3})`, `(n)<-[:T*2..2]-()-[:S|T*0..1]->(m)`, ``},
		{`MATCH (n:N {k: 3})-[r:T]->(m)`, `(n)-[r]->(m)`, `[[1, [3, 4], [["T", 3, 3]]]]`},
		{`MATCH (n:N {k: 3})-[r:T]->(m)`, `(m)<-[r]-(n)-[:S]->()`, `[[2, [4, 3, 3], [["T", 3, 3], ["S", 9, 3]]]]`},
		{`MATCH (n:N {k: 3})`, `(:N {k: 0})-[:T]->()`, `[[1, [0, 1], [["T", 0, 0]]]]`},
	} {
		subplan := reuseRows(t, e, c.match+` RETURN [p = `+c.pattern+` | `+parts+`] AS l`, nil)
		if c.want != "" && subplan != c.want+"|" {
			t.Errorf("%s: subplan\n got %s\nwant %s", c.pattern, subplan, c.want)
		}
		if !strings.Contains(subplan, "[[") {
			t.Errorf("%s: no path to compare: %s", c.pattern, subplan)
		}
		sorted := func(rows string) string { // the two routes may walk the matches in another order
			r := strings.Split(rows, "]]], [")
			for i := range r {
				r[i] = strings.Trim(r[i], "[]|")
			}
			slices.Sort(r)
			return strings.Join(r, " ; ")
		}
		evaluated := reuseRows(t, e, c.match+` UNWIND [[p = `+c.pattern+` | `+parts+`]] AS l RETURN l`, nil)
		if sorted(evaluated) != sorted(subplan) {
			t.Errorf("%s:\nevaluated %s\n  subplan %s", c.pattern, evaluated, subplan)
		}
	}
	// A path that mixes fixed and variable-length hops is wrong in the subplan, as in a
	// MATCH, so only the evaluator is checked: `MATCH p = (n)-[:T]->()-[:T*1..2]->()
	// RETURN length(p)` is null, and with the hops exchanged its nodes are out of order.
	checkLocal(t, e, "variable then fixed", `MATCH (n:N {k: 3}) UNWIND [[p = (n)-[s:T*2..2]->()-[r:T]->() | `+parts+`]] AS l RETURN l`, `[[3, [3, 4, 5, 0], [["T", 3, 3], ["T", 4, 4], ["T", 5, 5]]]]|`)
	checkLocal(t, e, "fixed then variable", `MATCH (n:N {k: 3}) UNWIND [[p = (n)-[r:T]->()-[s:T*1..1]->() | `+parts+`]] AS l RETURN l`, `[[2, [3, 4, 5], [["T", 3, 3], ["T", 4, 4]]]]|`)
	runWrite(t, e, `MATCH ()-[r:T {w: 3}]->() SET r.z = 8`)
	checkLocal(t, e, "bound relationship read in part", `MATCH (n:N {k: 3})-[r:T]->(m) WHERE r.w = 3 AND size([p = (n)-[r]->(m) WHERE any(x IN relationships(p) WHERE x.z = 8) | 1]) = 1 RETURN m.k`, `4|`)
	checkLocal(t, e, "filter on the path", `MATCH (n:N) WHERE any(l IN [p = (n)-->()-->() | length(p)] WHERE l = 2) AND size([p = (n)-[:S]->() WHERE length(p) = 1 | p]) = 1 RETURN n.k`, `3|`)
}

// TestLocalNames_GroupingKeys uses a subquery as a grouping key: its value is the
// group's, for every row and whatever else the projection holds.
func TestLocalNames_GroupingKeys(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, c := range []struct{ query, want string }{
		{`MATCH (n:N {k: 3}) RETURN COUNT { (n)-->(m) } AS a, count(*) AS c`, `1|1|`},
		{`MATCH (n:N {k: 3}) RETURN EXISTS { (n)<--(:N {k: 0}) } AS a, count(*) AS c`, `false|1|`},
		{`MATCH (n:N) RETURN EXISTS { (n)<--(:N {k: 0}) } AS a, count(*) AS c`, "false|5|\ntrue|1|"},
		{`MATCH (n:N) WITH COUNT { (n)-->(m:N) WHERE m.k > 2 } AS a, sum(n.k) AS s RETURN a, s`, "0|6|\n1|9|"},
		{`MATCH (n:N) RETURN COUNT { (n)-->(m:N) WHERE m.k > 2 }, sum(n.k)`, "0|6|\n1|9|"},
		{`MATCH (n:N) RETURN n.k AS k, EXISTS { MATCH (n)-->(m) WHERE m.k = 0 } AS a, count(*) AS c ORDER BY k DESC LIMIT 1`, `5|true|1|`},
	} {
		checkLocal(t, e, "grouping key", c.query, c.want)
	}
}

// TestLocalNames_AfterAggregation names a later column after a grouping key, or after an
// aggregate, of an earlier projection: it holds its own value.
func TestLocalNames_AfterAggregation(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	const head = `MATCH (n:N {k: 3}) WITH n.k AS x, count(*) AS c `
	for _, c := range []struct{ query, want string }{
		{head + `RETURN 1 AS x`, `1|`},
		{head + `RETURN x + 10 AS x, x AS c, c AS y`, `13|3|1|`},
		{head + `RETURN c AS x, x AS c`, `1|3|`},
		{head + `WITH x + 10 AS x RETURN x`, `13|`},
		{head + `WITH x, c WITH c, x * 2 AS x RETURN x, c`, `6|1|`},
		{head + `WITH x + 1 AS x, sum(c) AS c RETURN x + 1 AS x, c`, `5|1|`},
		{head + `MATCH (m:N {k: x}) RETURN m.k + 1 AS x, 'c' AS c`, `4|"c"|`},
		{head + `CALL { WITH x RETURN x + 1 AS y, count(*) AS d } RETURN y AS x, 0 AS y, d AS c`, `4|0|1|`},
		{head + `RETURN [(o:N {k: x})-->(m) | m.k] AS x, count(*) AS c`, `[4]|1|`},
		// The text of an expression is no name for its column once a variable of it is bound anew.
		{`WITH 3 AS x WITH x + 1 AS x RETURN x + 1 AS x`, `5|`},
		{`WITH 3 AS x WITH x + 1 AS x RETURN x + 1`, `5|`},
		{`WITH 3 AS x, 5 AS y WITH x + 1 AS y, y AS x RETURN x + 1 AS y`, `6|`},
		{`WITH [1, 2] AS l WITH [x IN l | x + 1] AS l WITH [x IN l | x + 1] AS l RETURN [x IN l | x + 1] AS l`, `[4, 5]|`},
		// A sort key that repeats a projected expression whole is its column, as in Neo4j
		// 5.26; a part of a key reads the new variable (TCK WithOrderBy4 [10]).
		{`UNWIND [1, 2, 3] AS x WITH -x AS x ORDER BY -x LIMIT 1 RETURN x`, `-3|`},
		{`UNWIND [1, 2, 3] AS x WITH -x AS x ORDER BY -x + 0 LIMIT 1 RETURN x`, `-1|`},
		{`UNWIND [1, 2, 3] AS x WITH [x IN [x, 0] | -x] AS x RETURN x ORDER BY x[0] LIMIT 1`, `[-3, 0]|`},
		{`UNWIND [1, 2, 3] AS x RETURN -x AS y, x AS z ORDER BY -x LIMIT 1`, `-3|3|`},
		{`UNWIND [1, 2, 3] AS x WITH x % 2 AS x, sum(x) AS s ORDER BY sum(x) RETURN collect(s) AS l`, `[2, 4]|`},
		{`MATCH (n:N {k: 3}) RETURN n.k AS x, count(*) AS c UNION ALL MATCH (n:N {k: 3}) RETURN 1 AS x, 2 AS c`, "1|2|\n3|1|"},
	} {
		checkLocal(t, e, "after an aggregation", c.query, c.want)
	}
}

// TestLocalNames_ColumnNames checks the names of the columns of unaliased
// comprehensions, beside an aggregate and without one, and that ORDER BY finds them.
func TestLocalNames_ColumnNames(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, c := range []struct{ query, columns string }{
		{`MATCH (n:N {k: 3}) RETURN [(n)-->(m) | m.k], size([(n)<--(m) WHERE m.k > 0 | m.k])`, `[(n)-[]->(m) | m.k]; size([(n)<--(m) WHERE m.k > 0 | m.k])`},
		{`MATCH (n:N {k: 3}) RETURN [(n)-->(m) | m.k], count(*)`, `[(n)-[]->(m) | m.k]; count(*)`},
		{`MATCH (n:N {k: 3}) RETURN [(n)-->(m) | m.k], count(*) + 1 AS c`, `[(n)-[]->(m) | m.k]; c`},
		{`MATCH (n:N) RETURN [(n)-->(m) | m.k] AS l, n.k AS k ORDER BY l DESC LIMIT 1`, `l; k`},
	} {
		res, err := e.Run(t.Context(), c.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		if got := strings.Join(res.Columns(), "; "); got != c.columns {
			t.Errorf("%s: columns %s, want %s", c.query, got, c.columns)
		}
		if err := res.Close(); err != nil {
			t.Error(err)
		}
	}
	checkLocal(t, e, "order by the alias", `MATCH (n:N) RETURN [(n)-->(m) | m.k] AS n, n.k AS k ORDER BY n DESC LIMIT 1`, `[5]|4|`)
}
