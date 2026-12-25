package cypher_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The levels of the operators, from the loosest to the tightest, as openCypher 1.0.0-M23
// (007895af, grammar/basic-grammar.xml) nests its productions.
const (
	levelOr         = iota // OrExpression
	levelXor               // XorExpression
	levelAnd               // AndExpression
	levelNot               // NotExpression
	levelComparison        // ComparisonExpression
	levelPredicate         // StringListNullPredicateExpression
	levelAdd               // AddOrSubtractExpression, and || of GQL
	levelMultiply          // MultiplyDivideModuloExpression
	levelPower             // PowerOfExpression
	levelSign              // UnaryAddOrSubtractExpression
	levelLabel             // NonArithmeticOperatorExpression with its NodeLabels
	levelPostfix           // NonArithmeticOperatorExpression: subscripts and names
	levelAtom              // Atom
)

// text4100 is an expression as text: with the fewest parentheses, and with every one.
type text4100 struct {
	level     int
	few, full string
}

// as returns the text of x where the grammar wants an expression of level at least.
func (x text4100) as(level int) string {
	if x.level < level {
		return "(" + x.few + ")"
	}
	return x.few
}

func atom4100(s string) text4100 { return text4100{levelAtom, s, s} }

// infix4100 is an operator that groups from the left.
func infix4100(level int, left text4100, op string, right text4100) text4100 {
	return text4100{
		level,
		left.as(level) + " " + op + " " + right.as(level+1),
		"(" + left.full + " " + op + " " + right.full + ")",
	}
}

func postfix4100(x text4100, op string) text4100 {
	return text4100{levelPredicate, x.as(levelPredicate) + " " + op, "(" + x.full + " " + op + ")"}
}

// gen4100 makes expressions of a wanted type, so that most have a value.
type gen4100 struct {
	r    *rand.Rand
	seen map[string]int // operators made
}

func (g *gen4100) op(ops ...string) string {
	op := testfw.Pick(g.r, ops)
	g.seen[op]++
	return op
}

func (g *gen4100) any(depth int) text4100 {
	return testfw.Pick(g.r, []func(int) text4100{g.boolean, g.number, g.text, g.list})(depth)
}

func (g *gen4100) boolean(depth int) text4100 {
	if depth == 0 {
		return atom4100(testfw.Pick(g.r, []string{"true", "false", "null", "$t"}))
	}
	d := depth - 1
	switch g.r.IntN(13) {
	case 0:
		return infix4100(levelOr, g.boolean(d), g.op("OR"), g.boolean(d))
	case 1:
		return infix4100(levelXor, g.boolean(d), g.op("XOR"), g.boolean(d))
	case 2:
		return infix4100(levelAnd, g.boolean(d), g.op("AND"), g.boolean(d))
	case 3:
		// Written in parentheses, an operand that begins with NOT keeps its place in the
		// tree: two NOT in a row are removed before the text is parsed.
		x := g.boolean(d)
		g.op("NOT")
		return text4100{levelNot, "NOT " + x.as(levelComparison), "(NOT " + x.full + ")"}
	case 4, 5:
		return g.comparison(d)
	case 6, 7:
		return postfix4100(g.any(d), g.op("IS NULL", "IS NOT NULL"))
	case 8:
		return infix4100(levelPredicate, g.any(d), g.op("IN"), g.list(d))
	case 9:
		return infix4100(levelPredicate, g.text(d), g.op("STARTS WITH", "ENDS WITH", "CONTAINS", "=~"), g.text(d))
	case 10, 11:
		return g.chain(d)
	}
	g.op("n:L")
	return text4100{levelLabel, "n:L", "(n:L)"}
}

// chain makes two or three predicates one after the other, half of them after a sign.
func (g *gen4100) chain(depth int) text4100 {
	x, name := g.any(depth), "chain"
	if g.r.IntN(2) == 0 {
		n := g.number(depth)
		x, name = text4100{levelSign, "-" + n.as(levelLabel), "(-" + n.full + ")"}, "signed chain"
	}
	n := 2 + g.r.IntN(2)
	for range n {
		switch g.r.IntN(4) {
		case 0:
			x = postfix4100(x, g.op("IS NULL", "IS NOT NULL"))
		case 1:
			x = infix4100(levelPredicate, x, g.op("STARTS WITH", "ENDS WITH", "CONTAINS"), g.text(depth))
		default:
			x = infix4100(levelPredicate, x, g.op("IN"), g.list(depth))
		}
	}
	g.op(fmt.Sprintf("%s of %d", name, n))
	return x
}

// comparison makes a chain: a < b = c is a < b AND b = c.
func (g *gen4100) comparison(depth int) text4100 {
	kind := testfw.Pick(g.r, []func(int) text4100{g.boolean, g.number, g.text})
	left := kind(depth)
	few, full := left.as(levelPredicate), ""
	for i := range 1 + g.r.IntN(2) {
		right, op := kind(depth), g.op("=", "<>", "<", ">", "<=", ">=")
		few += " " + op + " " + right.as(levelPredicate)
		pair := "(" + left.full + " " + op + " " + right.full + ")"
		if i > 0 {
			pair = "(" + full + " AND " + pair + ")"
		}
		left, full = right, pair
	}
	return text4100{levelComparison, few, full}
}

func (g *gen4100) number(depth int) text4100 {
	if depth == 0 {
		return atom4100(testfw.Pick(g.r, []string{"1", "2", "3", "0.5", "$i", "null", "size([1, 2])"}))
	}
	d := depth - 1
	switch g.r.IntN(6) {
	case 0, 1:
		return infix4100(levelAdd, g.number(d), g.op("+", "-"), g.number(d))
	case 2:
		return infix4100(levelMultiply, g.number(d), g.op("*", "/", "%"), g.number(d))
	case 3:
		return infix4100(levelPower, g.number(d), g.op("^"), g.number(d))
	case 4:
		x, sign := g.number(d), g.op("-", "+")
		return text4100{levelSign, sign + x.as(levelLabel), "(" + sign + x.full + ")"}
	}
	return g.member("n.i", "$m.a.i", "[1, 2, 3]", "$l")
}

func (g *gen4100) text(depth int) text4100 {
	if depth == 0 {
		return atom4100(testfw.Pick(g.r, []string{"'a'", "'b'", "'ab'", "'.*'", "$s", "null"}))
	}
	if g.r.IntN(4) == 0 {
		return g.member("n.s", "$m.a.s", "['a', 'b', 'c']", "$ls")
	}
	return infix4100(levelAdd, g.text(depth-1), g.op("+", "||"), g.text(depth-1))
}

// member is one of two properties, or an element of one of the lists.
func (g *gen4100) member(property, deep string, lists ...string) text4100 {
	if g.r.IntN(2) == 0 {
		return text4100{levelPostfix, testfw.Pick(g.r, []string{property, deep}), property}.same()
	}
	i := g.number(g.r.IntN(2))
	list := testfw.Pick(g.r, lists)
	g.op("[]")
	return text4100{levelPostfix, list + "[toInteger(" + i.few + ")]", list + "[toInteger(" + i.full + ")]"}
}

// same returns x with its short text for the long one: a name after a dot takes no other
// parentheses than those of the whole.
func (x text4100) same() text4100 {
	x.full = "(" + x.few + ")"
	return x
}

func (g *gen4100) list(depth int) text4100 {
	if depth == 0 {
		return atom4100(testfw.Pick(g.r, []string{"[1, 2]", "['a']", "[true, null]", "[]", "$l", "null"}))
	}
	d := depth - 1
	if g.r.IntN(3) == 0 {
		x := g.list(d)
		g.op("[..]")
		return text4100{levelPostfix, x.as(levelPostfix) + "[0..2]", "(" + x.full + "[0..2])"}
	}
	return infix4100(levelAdd, g.list(d), g.op("+"), g.any(d))
}

// treeOf4100 returns the tree of q as a text with every parenthesis.
func treeOf4100(t *testing.T, q string) string {
	t.Helper()
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return ast.Print(tree)
}

// engine4100 is an engine with the node n and the parameters of the expressions.
func engine4100(t *testing.T) (*cypher.Engine, map[string]any) {
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	if err := finishShape(e.RunInTx(t.Context(), "CREATE (:L {i: 3, s: 'ab', f: 'x', l: 'y'}), (:M {f: 'q'}), (:M {l: 'k'})", nil)); err != nil {
		t.Fatal(err)
	}
	return e, map[string]any{
		"t": true, "i": int64(2), "s": "ab", "l": []any{int64(1), int64(2)}, "ls": []any{"a", "ab"},
		"m": map[string]any{"a": map[string]any{"i": int64(1), "s": "b"}},
	}
}

// rows4100 returns the rows of q as text, or the error.
func rows4100(t *testing.T, e *cypher.Engine, q string, params map[string]any) (string, error) {
	t.Helper()
	res, err := e.RunAny(t.Context(), q, params)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Close() }()
	var rows []string
	for res.Next() {
		cells := make([]string, len(res.Columns()))
		for i := range cells {
			cells[i] = res.ValueAt(i).String()
		}
		rows = append(rows, strings.Join(cells, " "))
	}
	return strings.Join(rows, "; "), res.Err()
}

// TestPrecedenceOfEveryOperator pins that an expression written with the parentheses that
// openCypher's levels ask for has the tree and the value of the one with all of them
// (rmp #4100): `a + b IS NULL` was `a + (b IS NULL)`.
func TestPrecedenceOfEveryOperator(t *testing.T) {
	env := testfw.Begin(t)
	e, params := engine4100(t)
	g := &gen4100{r: env.Rand(), seen: map[string]int{}}
	n, values, fewer := testfw.AtLeast(env.Rand(), 600), 0, 0
	for range n {
		x := g.any(1 + g.r.IntN(4))
		few, full := "MATCH (n:L) RETURN "+x.few+" AS x", "MATCH (n:L) RETURN "+x.full+" AS x"
		if a, b := treeOf4100(t, few), treeOf4100(t, full); a != b {
			t.Errorf("%s\n is read as %s\n want     %s", x.few, a, b)
			continue
		}
		a, errA := rows4100(t, e, few, params)
		b, errB := rows4100(t, e, full, params)
		if a != b || (errA == nil) != (errB == nil) {
			t.Errorf("%s = %s, %v\n%s = %s, %v", x.few, a, errA, x.full, b, errB)
		}
		if errA == nil && a != "" {
			values++
		}
		if strings.Count(x.few, "(") < strings.Count(x.full, "(")-1 {
			fewer++
		}
	}
	if values < n/2 || fewer < n/3 {
		t.Errorf("of %d expressions %d have a value and %d lost inner parentheses: too few to prove it", n, values, fewer)
	}
	for _, op := range []string{
		"OR", "XOR", "AND", "NOT", "=", "<>", "<", ">", "<=", ">=", "IS NULL", "IS NOT NULL", "IN", "STARTS WITH",
		"ENDS WITH", "CONTAINS", "=~", "+", "-", "||", "*", "/", "%", "^", "n:L", "[]", "[..]",
		"chain of 2", "chain of 3", "signed chain of 2", "signed chain of 3",
	} {
		if g.seen[op] == 0 {
			t.Errorf("no expression with %s", op)
		}
	}
}

// TestPredicatesAfterArithmetic pins the values that the audit of rmp #4100 found wrong.
func TestPredicatesAfterArithmetic(t *testing.T) {
	testfw.Begin(t)
	e, params := engine4100(t)
	for _, tc := range []struct{ query, want string }{
		{"MATCH (n) WHERE n.f + n.l IS NOT NULL RETURN n.f, n.l", `"x" "y"`},
		{"MATCH (n) WHERE n.f + n.l IS NULL RETURN count(*)", "2"},
		{"MATCH (n:L) RETURN n.f + n.l IS NULL, n.i - 1 IS NULL, n.i * 2 ^ 2 IS NOT NULL, -n.i IS NULL, n.s || n.no IS NULL", "false false true false true"},
		{"RETURN 1 IN [1] + [2] IS NULL, 1 IN [1] IN [true], null IS NULL IN [true]", "false true true"},
		{"RETURN 1 IS NULL IN [false], $s + 'b' IN ['abb'] IN [true], -$i IN [-2], -$i IN [-2] IN [true] IS NULL", "true true true false"},
		{"RETURN 1 IS NOT NULL IN [false] IS NULL, 'a' IN ['a'] IS NULL IN [false], null IN [1] IS NULL IN [true]", "false true true"},
		// A regular expression is a string predicate, not a comparison.
		{"RETURN 'a' =~ 'a' = true, true = 'a' =~ 'a', 'a' + 'b' =~ 'ab' IS NULL, 'ab' =~ 'a' + 'b'", "true true false true"},
		{"RETURN [x IN [1] + [2]], [x IN [1, 2] WHERE x + 1 IS NOT NULL | x + null IS NULL]", "[1, 2] [true, true]"},
		{"MATCH (n) WHERE n:L IS NOT NULL AND n.i + 1 IS NULL OR n:L = true AND -n.i ^ 2 IN [9] RETURN count(*)", "3"},
	} {
		if got, err := rows4100(t, e, tc.query, params); err != nil || got != tc.want {
			t.Errorf("%s = %s, %v, want %s", tc.query, got, err, tc.want)
		}
	}
	if err := finishShape(e.RunInTx(t.Context(), "MATCH (n:L) SET n.missing = n.f + n.l IS NULL", nil)); err != nil {
		t.Fatal(err)
	}
	if got, err := rows4100(t, e, "MATCH (n:L) RETURN n.missing", nil); err != nil || got != "false" {
		t.Errorf("stored %s, %v, want false", got, err)
	}
	if _, err := parser.Parse("RETURN 1 + 1 IS NULL + 1"); err == nil {
		t.Error("an addition after a predicate is no expression of the grammar, and was accepted")
	}
}
