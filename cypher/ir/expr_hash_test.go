package ir

import (
	"math"
	"reflect"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// expressions4131 are expressions of every kind; each has another tree.
var expressions4131 = []string{
	"a", "b", "$a", "$b", "1", "2", "1.0", "2.5", "'a'", "'b'", "true", "false", "null",
	"a.k", "a.j", "b.k", "a.k.j", "`a.k`", "toString(a)", "toLower(a)", "toString(b)", "toString(a.k)", "coalesce(a, b)", "coalesce(b, a)",
	"a + b", "b + a", "a - b", "a + b + a", "a + (b + a)", "-a", "NOT a", "a IS NULL", "a IS NOT NULL",
	"a:A", "a:B", "a:A:B", "b:A", "[a, b]", "[b, a]", "[[a], b]", "[a, [b]]", "[]", "{k: a}", "{j: a}", "{k: b}", "{}",
	"a[0]", "a[1]", "a[0..1]", "a[..1]", "a[1..]", "a[b]",
	"CASE a WHEN 1 THEN 2 END", "CASE a WHEN 1 THEN 3 END", "CASE WHEN a THEN 2 END", "CASE a WHEN 1 THEN 2 ELSE 3 END",
	"[x IN a | x]", "[y IN a | y]", "[x IN b | x]", "[x IN a WHERE x]", "[x IN a WHERE x | x]", "all(x IN a WHERE x)", "any(x IN a WHERE x)",
	"reduce(s = 0, x IN a | s)", "reduce(s = 1, x IN a | s)", "reduce(z = 0, x IN a | z)",
	"a {.k}", "a {.j}", "a {.*}", "a {k: 1}", "[(a)-->(b) | b]", "[(a)-->(:A) | 1]", "[(a)-[:R]->(b) | b]", "exists((a)-->())", "exists((a)-->(:A))", "exists((a)<--(:A))",
	"EXISTS { (a)-->() }", "COUNT { (a)-->() }", "COUNT { (a)-->(:A) }", "COLLECT { MATCH (a)-->(b) RETURN b }",
}

// parse4131 returns the tree of the expression text.
func parse4131(t *testing.T, text string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("MATCH (a), (b) RETURN   " + text + " AS x")
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return q.(*ast.SingleQuery).Return.Projection.Items[0].Expr
}

// TestExprHash: two trees that [sameExpr] calls equal have one hash, wherever they stand, and the
// hash tells nearly all others apart.
func TestExprHash(t *testing.T) {
	testfw.Begin(t)
	table := newColumnSubst(0).t
	same := func(a, b ast.Expression) bool { return sameExpr(reflect.ValueOf(a), reflect.ValueOf(b)) }
	collisions := 0
	for i, x := range expressions4131 {
		for j, y := range expressions4131 {
			a, b := parse4131(t, x), parse4131(t, " "+y)
			if same(a, b) != (i == j) {
				t.Fatalf("%s and %s: equal is %v", x, y, i != j)
			}
			if hash := table.hash(a) == table.hash(b); i == j && !hash {
				t.Errorf("%s: two trees with two hashes", x)
			} else if i != j && hash {
				collisions++
				t.Logf("%s and %s have one hash", x, y)
			}
		}
	}
	if collisions > 2 { // exists(…) and EXISTS { … }, which the hash leaves to sameExpr
		t.Errorf("%d collisions", collisions)
	}
	zero, negative := &ast.FloatLiteral{}, &ast.FloatLiteral{Value: math.Copysign(0, -1)}
	if !same(zero, negative) || table.hash(zero) != table.hash(negative) {
		t.Error("0.0 and -0.0 are equal and have two hashes")
	}
}

// TestColumnSubst: the restrictions of a substitution hide the entries that a copy without them
// would lack, and leave the one they were made from as it was.
func TestColumnSubst(t *testing.T) {
	testfw.Begin(t)
	c := newColumnSubst(4)
	for i, text := range []string{"a.k", "b.k", "a.k + b.k", "toString(a)", "a.k"} { // the last one has a column
		c.add(parse4131(t, text), "c"+strconv.Itoa(i))
	}
	set := func(names ...string) map[string]struct{} {
		out := map[string]struct{}{}
		for _, n := range names {
			out[n] = struct{}{}
		}
		return out
	}
	for _, tc := range []struct {
		name string
		in   columnSubst
		want map[string]string // the column of each expression
	}{
		{"all", c, map[string]string{"a.k": "c0", "b.k": "c1", "a.k + b.k": "c2", "toString(a)": "c3"}},
		{"without a", c.without(set("a")), map[string]string{"b.k": "c1"}},
		{"without a and b", c.without(set("a")).without(set("b")), map[string]string{}},
		{"without a third", c.without(set("x")), map[string]string{"a.k": "c0", "b.k": "c1", "a.k + b.k": "c2", "toString(a)": "c3"}},
		{"without the column c1", c.withoutColumn("c1"), map[string]string{"a.k": "c0", "a.k + b.k": "c2", "toString(a)": "c3"}},
		{"without a and the column c1", c.without(set("a")).withoutColumn("c1"), map[string]string{}},
	} {
		columns := map[string]bool{}
		for _, text := range []string{"a.k", "b.k", "a.k + b.k", "toString(a)", "a", "b.j"} {
			got, ok := tc.in.column(parse4131(t, text))
			want, has := tc.want[text]
			if ok != has || got != want {
				t.Errorf("%s: %s is column %q (%v), want %q", tc.name, text, got, ok, want)
			}
			columns[want] = has
		}
		for i := range 5 {
			if name := "c" + strconv.Itoa(i); tc.in.targets(name) != columns[name] {
				t.Errorf("%s: targets(%s) is %v", tc.name, name, !columns[name])
			}
		}
	}
	if (columnSubst{}).targets("a") || !(columnSubst{}).empty() || c.empty() {
		t.Error("the empty substitution has a column, or the full one none")
	}
}

// TestLongPropertyMap_4131: a long inline map makes a bounded chain of predicates that together
// hold every key.
func TestLongPropertyMap_4131(t *testing.T) {
	testfw.Begin(t)
	for _, n := range []int{1, 2, manyKeys, manyKeys + 1, 2 * manyKeys, 1000} {
		ml := &ast.MapLiteral{}
		for i := range n {
			ml.Keys, ml.Values = append(ml.Keys, "k"+strconv.Itoa(i)), append(ml.Values, &ast.IntLiteral{Value: int64(i)})
		}
		leaf := NewAllNodesScan("a")
		levels, keys := 0, []string{}
		var chain []*Selection
		plan := buildPropertySelection("a", ml, leaf)
		for s, ok := plan.(*Selection); ok; s, ok = plan.(*Selection) {
			if s.Predicate != s.PredicateExpr.String() {
				t.Errorf("%d keys: the text is not that of the predicate", n)
			}
			levels, chain, plan = levels+1, append(chain, s), s.Child
		}
		if plan != LogicalPlan(leaf) {
			t.Fatalf("%d keys: %T under the chain", n, plan)
		}
		var depth func(e ast.Expression) int
		depth = func(e ast.Expression) int {
			b := e.(*ast.BinaryOp)
			if b.Operator == "AND" {
				return 1 + max(depth(b.Left), depth(b.Right))
			}
			keys = append(keys, b.Left.(*ast.Property).Key+"="+b.Right.String())
			return 1
		}
		deepest := 0
		for i := len(chain) - 1; i >= 0; i-- { // from the scan up
			deepest = max(deepest, depth(chain[i].PredicateExpr))
		}
		if len(keys) != n || levels > manyKeys+1 || deepest > manyKeys+10 {
			t.Fatalf("%d keys: %d tested, in %d predicates of depth %d", n, len(keys), levels, deepest)
		}
		for i, k := range keys {
			if want := "k" + strconv.Itoa(i) + "=" + strconv.Itoa(i); k != want {
				t.Fatalf("%d keys: key %d is %s, want %s", n, i, k, want)
			}
		}
	}
}
