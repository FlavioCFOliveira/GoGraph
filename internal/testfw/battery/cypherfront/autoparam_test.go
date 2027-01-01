package cypherfront_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// noExtraction is a comment that switches literal extraction off for the statement
// that carries it: StripLiterals leaves a text holding its reserved prefix alone.
const noExtraction = " /*" + parser.AutoParamPrefix + "*/"

// fixtureEngine returns an engine over a small random graph of schema.
func fixtureEngine(t *testing.T, r *rand.Rand) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	const nodes = 12
	parts := make([]string, 0, 3*nodes)
	for i := range nodes {
		parts = append(parts, fmt.Sprintf("(n%d:%s {i: %d, s: '%s', f: %d.5, b: %v})", i, testfw.Pick(r, schema.Labels),
			r.IntN(4), testfw.Pick(r, []string{"a", "ab", "b", ""}), r.IntN(3), r.IntN(2) == 0))
	}
	for range 2 * nodes {
		parts = append(parts, fmt.Sprintf("(n%d)-[:%s {i: %d}]->(n%d)", r.IntN(nodes), testfw.Pick(r, schema.RelTypes), r.IntN(3), r.IntN(nodes)))
	}
	for _, q := range []string{"CREATE " + strings.Join(parts, ", "), "CREATE INDEX ix_a_i FOR (n:A) ON (n.i) OPTIONS {indexType: 'btree'}"} {
		if out := runRows(eng, q, nil); strings.HasPrefix(out, "error") {
			t.Fatalf("%s: %s", q, out)
		}
	}
	return eng
}

// runRows runs q and renders its columns and its rows as a sorted bag, or its
// failure, whose text may name the extracted parameter.
func runRows(eng *cypher.Engine, q string, params map[string]any) string {
	res, err := eng.RunInTxAny(context.Background(), q, params)
	if err != nil {
		return "error before the first row"
	}
	var rows []string
	for res.Next() {
		row := make([]string, len(res.Columns()))
		for i := range row {
			row[i] = cyphergen.Render(cyphergen.FromEngine(res.ValueAt(i)))
		}
		rows = append(rows, strings.Join(row, " | "))
	}
	cols := strings.Join(res.Columns(), " | ")
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return "error"
	}
	slices.Sort(rows)
	return cols + "\n" + strings.Join(rows, "\n")
}

// planIndependent reports whether q only reads and its rows, as a bag, do not
// depend on the order a plan produces them in.
func planIndependent(tree ast.Query) bool {
	for _, b := range ast.QueryBranches(tree) {
		if len(b.UpdatingClauses) > 0 {
			return false
		}
	}
	for n := range ast.Walk(tree) {
		switch n := n.(type) {
		case *ast.With:
			if n.Projection.Skip != nil || n.Projection.Limit != nil {
				return false
			}
		case *ast.Return:
			if n.Projection.Skip != nil || n.Projection.Limit != nil {
				return false
			}
		case *ast.FunctionInvocation:
			switch strings.ToLower(n.Name) {
			case "collect", "sum", "avg", "stdev", "stdevp":
				return false // element order, rounding
			}
		}
	}
	return true
}

// literalTemplates hold a literal in each position the extractor may hoist
// (parser.AutoParamsAdmitted, rules A1 to A3); # is an integer, @ a string, % a float.
var literalTemplates = []string{
	"MATCH (a:A {i: #}) RETURN a.s AS x",
	"MATCH (a {s: @, i: #})-[r]->(b) RETURN id(a) AS x, id(b) AS y",
	"MATCH (a:A)-[r:T {i: #}]->(b) RETURN id(r) AS x",
	"MATCH (a:A) WHERE a.i = # RETURN id(a) AS x",
	"MATCH (a:A) WHERE # < a.i AND a.i <= # RETURN id(a) AS x",
	"MATCH (a) WHERE a.i <> # OR a.f >= # RETURN id(a) AS x",
	"MATCH (a) WHERE a.s STARTS WITH @ RETURN id(a) AS x",
	"MATCH (a) WHERE a.s ENDS WITH @ OR a.s CONTAINS @ RETURN id(a) AS x",
	"MATCH (a:A) WHERE a.i IN [#, #] RETURN id(a) AS x",
	"MATCH (a) WHERE a.s IN [@, #, @] RETURN id(a) AS x",
	"MATCH (a) WHERE a.i = @ RETURN id(a) AS x",
	"MATCH (a) WHERE a.s > # RETURN id(a) AS x",
	"OPTIONAL MATCH (a:B {i: #}) RETURN a.s AS x",
	"MATCH (a:A {i: #}) WITH a MATCH (b:B) WHERE b.i = a.i AND b.s = @ RETURN id(a) AS x, id(b) AS y",
	"MATCH (a {i: #}) RETURN a.s AS x UNION MATCH (a {s: @}) RETURN a.s AS x",
	"MATCH (a) WHERE a.i = # RETURN a.i = #",
	"MATCH (a) WHERE COUNT { (a)-->() } > # RETURN id(a) AS x",
	"MATCH (a)-[*1..2]->(b {i: #}) RETURN id(a) AS x, id(b) AS y",
	"MATCH (a:A {i: -#}) RETURN id(a) AS x",
	"MATCH (a:A) WHERE a.i > -# AND a.i < % RETURN id(a) AS x",
	"MATCH (a {f: %}) WHERE a.f IN [%, -%, #] RETURN id(a) AS x",
	"MATCH (a) WHERE -% < a.f OR a.i - # = -# RETURN id(a) AS x",
}

func literal(r *rand.Rand, kind parser.AutoParamKind) string {
	switch kind {
	case parser.AutoInteger:
		return strconv.Itoa(r.IntN(4))
	case parser.AutoFloat:
		return strconv.Itoa(r.IntN(4)) + testfw.Pick(r, []string{".0", ".5"})
	}
	return "'" + testfw.Pick(r, []string{"a", "ab", "b", "", "0", "it\\'s"}) + "'"
}

func fillTemplate(r *rand.Rand, tmpl string) string {
	var b strings.Builder
	for _, c := range tmpl {
		switch c {
		case '#':
			b.WriteString(literal(r, parser.AutoInteger))
		case '@':
			b.WriteString(literal(r, parser.AutoString))
		case '%':
			b.WriteString(literal(r, parser.AutoFloat))
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// TestAutoParamSameResult runs statements in their literal form, with extraction
// switched off, and as the engine runs them: after a sibling with other literals of
// the same kinds, so a shared plan was compiled for values that are not theirs. The
// results are the same rows, or both fail.
func TestAutoParamSameResult(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	eng := fixtureEngine(t, r)
	shared := 0
	check := func(q string, params map[string]any) {
		t.Helper()
		tree, err := parser.Parse(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if !planIndependent(tree) {
			return
		}
		stripped, hoisted, ok := parser.StripLiterals(q)
		if !ok {
			return
		}
		if _, _, again := parser.StripLiterals(q + noExtraction); again {
			t.Fatalf("%q does not switch the extraction off", noExtraction)
		}
		sibling := stripped
		for _, p := range hoisted {
			sibling = strings.Replace(sibling, "$`"+p.Name+"`", literal(r, p.Kind), 1)
		}
		if s, _, ok := parser.StripLiterals(sibling); !ok || s != stripped {
			t.Fatalf("the sibling %s of %s has another shape", sibling, q)
		}
		st, err := parser.Parse(stripped)
		if err != nil {
			t.Errorf("%s is rewritten to %s, which does not parse: %v", q, stripped, err)
			return
		}
		if parser.AutoParamsAdmitted(st, stripped) {
			shared++
		}
		runRows(eng, sibling, params)
		want := runRows(eng, q+noExtraction, params)
		if got := runRows(eng, q, params); got != want {
			t.Errorf("%s\n params %v\n extracted, after %s:\n%s\n literal:\n%s", q, params, sibling, got, want)
		}
	}
	for _, tmpl := range literalTemplates {
		for range testfw.AtLeast(r, 6) {
			check(fillTemplate(r, tmpl), nil)
		}
	}
	for range testfw.AtLeast(r, 150) {
		q, params := cyphergen.Gen(r, schema, testfw.Pick(r, []cyphergen.Profile{cyphergen.Fragment, cyphergen.Full}))
		check(q, params)
	}
	t.Logf("%d statements ran on a shared plan", shared)
	if shared < 80 {
		t.Fatalf("only %d statements ran on a shared plan", shared)
	}
}
