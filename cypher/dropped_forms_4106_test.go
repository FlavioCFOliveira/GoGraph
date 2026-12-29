package cypher_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// dropped4106 are expressions of which the engine dropped a part and gave a value for the
// rest. agg says that the expression is an aggregate, so only a projection may hold it.
var dropped4106 = []struct {
	expr, message string
	agg           bool
}{
	{"reduce(s = 0, x IN [1, 2, 3] WHERE x > 1 | s + x)", "reduce() has no WHERE", false},
	{"any([x IN [1, 2] | x > 5])", `unknown function "any"`, false},
	{"none([x IN [1, 2] | x > 5])", `unknown function "none"`, false},
	{"all([x IN [1, 2] | false])", `unknown function "all"`, false},
	{"single([x IN [1] | false])", `unknown function "single"`, false},
	{"any([x IN [1, 2] WHERE x > 5])", `unknown function "any"`, false},
	{"ANY([x IN [true]])", `unknown function "ANY"`, false},
	{"any([true])", `unknown function "any"`, false},
	{"all()", `unknown function "all"`, false},
	{"max(1, 0)", "max() takes 1 argument(s), got 2", true},
	{"max(1, 0, 7)", "max() takes 1 argument(s), got 3", true},
	{"max()", "max() takes 1 argument(s), got 0", true},
	{"min(1, 0)", "min() takes 1 argument(s), got 2", true},
	{"count(1, 'y')", "count() takes 1 argument(s), got 2", true},
	{"count(DISTINCT 1, 'y')", "count() takes 1 argument(s), got 2", true},
	{"count()", "count() takes 1 argument(s), got 0", true},
	{"collect()", "collect() takes 1 argument(s), got 0", true},
	{"sum(1, 2)", "sum() takes 1 argument(s), got 2", true},
	{"avg(1, 2)", "avg() takes 1 argument(s), got 2", true},
	{"stDev(1, 2)", "stDev() takes 1 argument(s), got 2", true},
	{"stDevP()", "stDevP() takes 1 argument(s), got 0", true},
	{"percentileDisc(1, 0.5, 9)", "percentileDisc() takes 2 argument(s), got 3", true},
	{"percentileDisc(1)", "percentileDisc() takes 2 argument(s), got 1", true},
	{"percentileCont(1, 0.5, 9)", "percentileCont() takes 2 argument(s), got 3", true},
}

// Forms of which a part was dropped are refused when the statement is compiled, on every
// path and wherever they stand (rmp #4106).
func TestDroppedFormsRefused_4106(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	if err := runInTxPath4099(t, e, "CREATE (:A {k: 1})-[:R]->(:A {k: 2})"); err != nil {
		t.Fatal(err)
	}
	projections := []string{
		"RETURN $ AS a",
		"MATCH (n:A) RETURN n.k AS k, [$] AS a ORDER BY k",
		"MATCH (n:A) WITH n.k AS k, $ AS a RETURN a",
		"RETURN EXISTS { MATCH (n) WITH $ AS a RETURN a } AS a",
		"RETURN COUNT { MATCH (n) RETURN $ AS a } AS a",
		"RETURN COLLECT { MATCH (n) RETURN $ AS a } AS a",
		"CALL { RETURN $ AS a } RETURN a",
		"RETURN 1 AS a UNION RETURN $ AS a",
		"MATCH (n:A) WITH count(*) AS c, $ AS a CREATE (:B {k: c, a: a})",
	}
	places := []string{
		"MATCH (n:A) WHERE $ = 1 RETURN n",
		"MATCH (n:A {k: $}) RETURN n",
		"MATCH (n:A) RETURN n ORDER BY $",
		"UNWIND [$] AS a RETURN a",
		"RETURN [x IN [1] WHERE $ = 1 | x] AS a",
		"RETURN CASE WHEN true THEN 1 ELSE $ END AS a",
		"MATCH (n:A) RETURN [(n)-->(m) WHERE $ = 1 | m.k] AS a",
		"CREATE (:B {k: $})",
		"MERGE (b:B {k: 1}) ON CREATE SET b.a = $",
		"MATCH (n:A) SET n.a = $",
		"FOREACH (x IN [1] | CREATE (:B {k: $}))",
		"UNWIND [1] AS i CALL { WITH i CREATE (:B {k: $}) } IN TRANSACTIONS",
	}
	for _, d := range dropped4106 {
		texts := projections
		if !d.agg {
			texts = append(texts[:len(texts):len(texts)], places...)
		}
		for _, text := range texts {
			for _, p := range ignoredPaths4099 {
				if strings.Contains(text, "IN TRANSACTIONS") && p.name == "ExplicitTx" {
					continue // refused there for what it is
				}
				query := p.prefix + strings.Replace(text, "$", d.expr, 1)
				if err := p.run(t, e, query); err == nil || !strings.Contains(err.Error(), d.message) {
					t.Errorf("%s: %s: got %v, want %q", p.name, query, err, d.message)
				}
			}
			query := strings.Replace(text, "$", d.expr, 1)
			if err := finishShape(e.RunStreamed(t.Context(), query, nil)); err == nil || !strings.Contains(err.Error(), d.message) {
				t.Errorf("RunStreamed: %s: got %v, want %q", query, err, d.message)
			}
		}
	}
	if got, err := rows4100(t, e, "MATCH (b:B) RETURN count(b)", nil); err != nil || got != "0" {
		t.Errorf("the refused statements wrote %s nodes, %v", got, err)
	}
}

// The right forms beside the refused ones keep their values.
func TestDroppedFormsBeside_4106(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct{ query, want string }{
		{"RETURN reduce(s = 0, x IN [1, 2, 3] | s + x), reduce(s = 0, x IN [x IN [1, 2, 3] WHERE x > 1] | s + x)", "6 5"},
		{"RETURN any(x IN [1, 2] WHERE x > 5), ALL(x IN [1, 2] WHERE x > 0), none(x IN [1] WHERE x > 5), single(x IN [1, 2] WHERE x = 2)", "false true true true"},
		{"RETURN any(x IN [y IN [1, 2] | y > 1] WHERE x), size([x IN [1, 2] | x > 5])", "true 2"},
		{"WITH 1 AS any, 2 AS all RETURN any + all", "3"},
		{"UNWIND [1, 5] AS x RETURN max(x), min(x), count(x), collect(x), sum(x), avg(x), percentileDisc(x, 0.5), percentileCont(x, 0.5)", "5 1 2 [1, 5] 6 3 1 3"},
		// `*` is the name of a variable here.
		{"UNWIND [1, null] AS `*` RETURN count(`*`), count(*), count(`*`) + count(*), collect(`*`)", "1 2 3 [1]"},
		{"UNWIND [1, null] AS `*` RETURN count(*), count(`*`), count(*) - count(`*`), count(DISTINCT `*`)", "2 1 1 1"},
		{"UNWIND [1, null] AS `*` WITH count(*) AS a, count(`*`) AS b ORDER BY count(`*`), count(*) RETURN a, b", "2 1"},
	} {
		if got, err := rows4100(t, e, tc.query, nil); err != nil || got != tc.want {
			t.Errorf("%s = %s, %v, want %s", tc.query, got, err, tc.want)
		}
	}
	// Printed, a quantifier is one again.
	q := "RETURN any(x IN [1, 2] WHERE (x > 1)) AS a, all(x IN [1]) AS b"
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	again, err := parser.Parse(ast.Print(tree))
	if err != nil || ast.Print(again) != ast.Print(tree) || strings.Contains(ast.Print(tree), "any([") {
		t.Errorf("printed as %s, %v", ast.Print(tree), err)
	}
}

// hostNames4106 is a registry with functions of the names of the language.
type hostNames4106 struct{}

func (hostNames4106) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == "any" || name == "max" {
		return func(args []expr.Value) (expr.Value, error) {
			return expr.StringValue(name + expr.ListValue(args).String()), nil
		}, true
	}
	return funcs.DefaultRegistry.Resolve(name)
}

// A function of the host is called with what the text gives it, also where its name is one
// of the language.
func TestDroppedFormsOfTheHost_4106(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), hostNames4106{})
	want := `"any[[2, 4]]" "any[[2]]" true "max[1, 2]"`
	got, err := rows4100(t, e, "RETURN any([x IN [1, 2] | x * 2]), any([x IN [1, 2] WHERE x > 1]), any(x IN [1, 2] WHERE x > 1), max(1, 2)", nil)
	if err != nil || strings.ReplaceAll(got, `\"`, `"`) != want {
		t.Errorf("got %s, %v, want %s", got, err, want)
	}
	if err := runPath4099(t, e, "RETURN all([true])"); err == nil || errors.Is(err, cypher.ErrInternalPanic) {
		t.Errorf("all([true]): %v", err)
	}
}
