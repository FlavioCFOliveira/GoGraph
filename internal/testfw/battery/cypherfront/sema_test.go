package cypherfront_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	_ "github.com/FlavioCFOliveira/GoGraph/cypher" // registers the known functions with sema
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// semaSubTypes are the compile-time error details of the TCK that package sema
// declares it raises.
var semaSubTypes = []string{
	sema.SubTypeUndefinedVariable, sema.SubTypeVariableTypeConflict, sema.SubTypeInvalidArgumentType,
	sema.SubTypeInvalidAggregation, sema.SubTypeVariableAlreadyBound, sema.SubTypeColumnNameConflict,
	sema.SubTypeUnknownFunction, sema.SubTypeRelationshipUniqueness, sema.SubTypeNegativeIntegerArgument,
	sema.SubTypeAmbiguousAggregationExpression, sema.SubTypeNoVariablesInScope, sema.SubTypeNoExpressionAlias,
}

// TestInvalidStatements generates statements with one deliberate defect and checks
// the error: DefectSyntax is refused by the parser, DefectUndefinedVariable and
// each defect of the table by semantic analysis, under the TCK's name for it.
func TestInvalidStatements(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	seen := map[cyphergen.Defect]int{}
	for range testfw.AtLeast(r, 200) {
		q, _, d := cyphergen.GenInvalid(r, schema)
		seen[d]++
		tree, err := parser.Parse(q)
		if d == cyphergen.DefectSyntax {
			var pe *parser.ParseError
			if !errors.As(err, &pe) {
				t.Errorf("%s: error %v (%T), want *parser.ParseError", q, err, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s does not parse: %v", q, err)
			continue
		}
		checkSemantic(t, q, tree, sema.SubTypeUndefinedVariable)
	}
	if len(seen) != 2 {
		t.Fatalf("defects drawn: %v, want both kinds", seen)
	}
	// Each defect follows each valid prefix; every prefix binds a, b and v.
	prefixes := []string{"MATCH (a:A)-[v]->(b) ", "MATCH (a) MATCH (b) WITH a, b, 1 AS v ", "UNWIND [1] AS v MATCH (a), (b) WHERE a.i = v "}
	for _, c := range []struct{ defect, subType string }{
		{"RETURN a.i AS x, a.s + count(*) AS y, count(b) + b.i AS z", sema.SubTypeAmbiguousAggregationExpression},
		{"RETURN a.i AS x ORDER BY count(b)", sema.SubTypeInvalidAggregation},
		{"RETURN a.i AS x, b.i AS x", sema.SubTypeColumnNameConflict},
		{"RETURN noSuchFunction(a) AS x", sema.SubTypeUnknownFunction},
		{"RETURN a.i AS x LIMIT -1", sema.SubTypeNegativeIntegerArgument},
		{"RETURN a.i AS x SKIP -1", sema.SubTypeNegativeIntegerArgument},
		{"WITH a.i RETURN 1 AS x", sema.SubTypeNoExpressionAlias},
		{"RETURN 1 AND true AS x", sema.SubTypeInvalidArgumentType},
		{"RETURN NOT 'a' AS x", sema.SubTypeInvalidArgumentType},
		{"CREATE (a {i: 1})", sema.SubTypeVariableAlreadyBound},
		{"MATCH ()-[a]->() RETURN 1 AS x", sema.SubTypeVariableTypeConflict},
		{"MATCH (c)-[e]->()-[e]->() RETURN 1 AS x", sema.SubTypeRelationshipUniqueness},
		{"RETURN [z IN [1] | z] AS x, z AS y", sema.SubTypeUndefinedVariable},
		{"WITH a RETURN b", sema.SubTypeUndefinedVariable},
	} {
		for _, prefix := range prefixes {
			q := prefix + c.defect
			tree, err := parser.Parse(q)
			if err != nil {
				t.Errorf("%s does not parse: %v", q, err)
				continue
			}
			if c.subType == sema.SubTypeVariableTypeConflict && strings.Contains(prefix, "WITH") {
				t.Run("awaits", func(t *testing.T) {
					testfw.Begin(t)
					testfw.AwaitsFix(t, findingKind)
					checkSemantic(t, q, tree, c.subType)
				})
				continue
			}
			checkSemantic(t, q, tree, c.subType)
		}
	}
}

func checkSemantic(t *testing.T, q string, tree ast.Query, subType string) {
	t.Helper()
	got := sema.MapToBolt(sema.Analyse(tree))
	if got == nil {
		t.Errorf("%s is accepted, want SyntaxError.%s", q, subType)
		return
	}
	if got.Category != sema.CategorySyntaxError || got.SubType != subType {
		t.Errorf("%s: %s.%s, want SyntaxError.%s", q, got.Category, got.SubType, subType)
	}
	var scope *sema.ScopeError
	if len(got.Errors) == 0 || !errors.As(got, &scope) {
		t.Errorf("%s: SemanticError carries no ScopeError", q)
	}
}

// TestTCKCompileErrors checks semantic analysis against the TCK itself: a scenario
// that expects a SyntaxError with a detail sema declares is refused under that
// detail, and a scenario that expects no error of that kind is accepted. A scenario
// whose error needs a parameter's value or a procedure's signature is left to the
// engine, which has them.
func TestTCKCompileErrors(t *testing.T) {
	testfw.Begin(t)
	all, err := tckScenarios()
	if err != nil {
		t.Fatal(err)
	}
	checked, valid := 0, 0
	var awaiting []string
	for _, s := range all {
		tree, err := parser.Parse(s.Query)
		if err != nil {
			continue // refused earlier; the TCK runner checks which are
		}
		want := s.SyntaxErrorType
		if want != "" && !slices.Contains(semaSubTypes, want) {
			continue
		}
		var got string
		serr := sema.MapToBolt(sema.Analyse(tree))
		if serr != nil && serr.Category == sema.CategorySyntaxError {
			got = serr.SubType
		}
		if want == "" {
			valid++
		} else {
			checked++
		}
		if got == want || got == "" && (strings.Contains(s.Query, "$") || strings.Contains(s.Query, "CALL test.")) {
			continue
		}
		msg := fmt.Sprintf("%s %s: detail %q (%v), want %q\n%s", s.File, s.Name, got, serr, want, s.Query)
		if tckDetailKnown[tckDetail{got, want}] || got == "" && strings.HasSuffix(s.File, "/Graph9.feature") {
			awaiting = append(awaiting, msg)
			continue
		}
		t.Error(msg)
	}
	t.Logf("%d scenarios with a detail of sema, %d without; %d await a fix", checked, valid, len(awaiting))
	if checked < 100 || valid < 1000 {
		t.Fatal("the TCK scenarios are not exercised")
	}
	if len(awaiting) > 0 {
		t.Run("awaits", func(t *testing.T) {
			testfw.Begin(t)
			testfw.AwaitsFix(t, findingTCKDetail)
			for _, msg := range awaiting {
				t.Error(msg)
			}
		})
	}
}

// TestInferType checks the literal type rules: an operator over literals of the
// wrong type gives a *TypeError, over the right ones the type of its result.
func TestInferType(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		expr string
		want sema.CypherType
		bad  bool
	}{
		{expr: "1 + 2", want: sema.TypeInteger},
		{expr: "1 + 2.0", want: sema.TypeFloat},
		{expr: "'a' + 'b'", want: sema.TypeString},
		{expr: "[1] + [2]", want: sema.TypeList},
		{expr: "true AND false", want: sema.TypeBoolean},
		{expr: "1 < 2", want: sema.TypeBoolean},
		{expr: "true - 1", bad: true},
		{expr: "'a' * 2", bad: true},
		{expr: "1 AND true", bad: true},
		{expr: "NOT 1", bad: true},
	} {
		tree, err := parser.Parse("RETURN " + c.expr + " AS x")
		if err != nil {
			t.Fatal(err)
		}
		got, err := sema.InferType(tree.(*ast.SingleQuery).Return.Projection.Items[0].Expr)
		var te *sema.TypeError
		if c.bad != errors.As(err, &te) || !c.bad && (err != nil || got != c.want) {
			t.Errorf("InferType(%s) = %v, %v; want %v, type error %v", c.expr, got, err, c.want, c.bad)
		}
	}
}

// paramSamples holds one value of each kind a property constraint can declare.
var paramSamples = map[expr.Kind]expr.Value{
	expr.KindInteger: expr.IntegerValue(1), expr.KindFloat: expr.FloatValue(1.5),
	expr.KindString: expr.StringValue("a"), expr.KindBool: expr.BoolValue(true),
}

// TestParamTypes checks that CheckParams accepts exactly the values of the kind
// InferParamTypesWithResolver derives for a parameter (an Integer and a Float stand
// for each other), and that CollectParamNames names what CheckParamPresence
// requires.
func TestParamTypes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	kinds := slices.Sorted(maps.Keys(paramSamples))
	numeric := func(k expr.Kind) bool { return k == expr.KindInteger || k == expr.KindFloat }
	for range testfw.AtLeast(r, 50) {
		kind := testfw.Pick(r, kinds)
		pred := testfw.Pick(r, []string{"a.i = $p", "$p = a.i"})
		q := "MATCH (a:A) WHERE " + pred + " RETURN a.s AS x, $other AS y"
		tree, err := parser.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := ir.FromAST(tree)
		if err != nil {
			t.Fatal(err)
		}
		if got := sema.InferParamTypes(plan); len(got) != 0 {
			t.Errorf("InferParamTypes without a resolver infers %v", got)
		}
		inferred := sema.InferParamTypesWithResolver(plan, func(label, prop string) (expr.Kind, bool) {
			return kind, label == "A" && prop == "i"
		})
		if len(inferred) != 1 || inferred["p"] != kind {
			t.Fatalf("%s: inferred %v, want p of kind %v", q, inferred, kind)
		}
		for k, v := range paramSamples {
			params := map[string]expr.Value{"p": v, "other": expr.Null}
			err := sema.CheckParams(inferred, params)
			var pte *sema.ParamTypeError
			if ok := k == kind || numeric(k) && numeric(kind); ok != (err == nil) || !ok && !errors.As(err, &pte) {
				t.Errorf("%s: parameter of kind %v against %v: error %v (%T)", q, k, kind, err, err)
			}
			refs := sema.CollectParamNames(tree)
			if !slices.Equal(refs, []string{"other", "p"}) {
				t.Fatalf("CollectParamNames = %v", refs)
			}
			if err := sema.CheckParamPresence(refs, params); err != nil {
				t.Error(err)
			}
			delete(params, "other")
			var missing *sema.ErrParamMissing
			if err := sema.CheckParamPresence(refs, params); !errors.As(err, &missing) || missing.Name != "other" {
				t.Errorf("CheckParamPresence without other: %v", err)
			}
		}
	}
}
