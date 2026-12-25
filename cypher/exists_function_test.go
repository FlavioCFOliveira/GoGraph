package cypher_test

// exists_function_test.go — rmp #3840: the predicate function exists() of
// openCypher 9, over a property and over a relationship pattern.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// existsEngine returns an engine over n nodes in random relationships. Each node
// and each relationship has the property p or not; some of either have it and some
// do not.
func existsEngine(t *testing.T, r *rand.Rand, n int) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	props := func(i int) string {
		if i > 1 && r.IntN(2) == 0 || i == 0 {
			return fmt.Sprintf("{i: %d, p: %d}", i, r.IntN(3))
		}
		return fmt.Sprintf("{i: %d}", i)
	}
	for i := range n {
		productRows(t, eng, fmt.Sprintf("CREATE (:%s %s)", [...]string{"A", "B"}[r.IntN(2)], props(i)), nil)
	}
	for i := range n {
		productRows(t, eng, fmt.Sprintf("MATCH (a {i: %d}) MATCH (b {i: %d}) CREATE (a)-[:%s %s]->(b)",
			r.IntN(n/2), r.IntN(n), [...]string{"R", "S"}[r.IntN(2)], props(i)), nil)
	}
	return eng
}

// existsPlaces are the clauses that evaluate a predicate over v.
var existsPlaces = []string{
	"%s WHERE %s RETURN v.i AS i ORDER BY i",
	"%s WHERE NOT %s RETURN v.i AS i ORDER BY i",
	"%s WHERE %s AND id(v) >= 0 RETURN v.i AS i ORDER BY i",
	"%s RETURN v.i AS i, %s AS e ORDER BY i",
	"%s WITH v, %s AS e WHERE e RETURN v.i AS i ORDER BY i",
	"%s RETURN %s AS e, count(*) AS c ORDER BY e",
	"%s RETURN sum(CASE WHEN %s THEN 1 ELSE 0 END) AS c",
	"%s RETURN v.i AS i ORDER BY %s, i",
	"%s WHERE %s SET v.seen = 1 RETURN v.i AS i ORDER BY i",
}

// TestExistsFunction compares exists() in every clause with the expression it
// stands for.
func TestExistsFunction(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := existsEngine(t, env.Rand(), 16)
	productRows(t, eng, "CREATE INDEX FOR (n:A) ON (n.p)", nil)
	const node, rel = "MATCH (v)", "MATCH (a)-[v]->(b)"
	for _, c := range []struct{ match, call, same string }{
		{node, "exists(v.p)", "v.p IS NOT NULL"},
		{"MATCH (v:A)", "EXISTS(v.p)", "v.p IS NOT NULL"},
		{node, "exists((v.p))", "v.p IS NOT NULL"},
		{node, "(exists(v.p) = true)", "v.p IS NOT NULL"},
		{rel, "exists(v.p)", "v.p IS NOT NULL"},
		{rel, "(exists(v.p) OR exists(b.p))", "(v.p IS NOT NULL OR b.p IS NOT NULL)"},
		{"MATCH (n) WITH n, n {.i, .p} AS v", "exists(v.p)", "v.p IS NOT NULL"},
		{"MATCH (n) OPTIONAL MATCH (n)-[v]->()", "exists(v.p)", "v.p IS NOT NULL"},
		{node, "exists((v)-[:R]->())", "EXISTS { (v)-[:R]->() }"},
		{node, "exists((v)<-[:R|S]-(:B)-->({p: 1}))", "EXISTS { (v)<-[:R|S]-(:B)-->({p: 1}) }"},
		{node, "exists((v)-[:R*1..2]->(:A))", "EXISTS { (v)-[:R*1..2]->(:A) }"},
		{rel, "exists((b)-->(a))", "EXISTS { (b)-->(a) }"},
	} {
		t.Run(c.match+"/"+c.call, func(t *testing.T) {
			for _, place := range existsPlaces {
				if strings.Contains(c.match, " AS v") && (strings.Contains(place, "SET") || strings.Contains(place, "id(v)")) {
					continue // v is a map
				}
				q, same := fmt.Sprintf(place, c.match, c.call), fmt.Sprintf(place, c.match, c.same)
				got, err := tryProductRows(eng, q, nil)
				if err != nil {
					t.Errorf("%s: %v", q, err)
					continue
				}
				if want := productRows(t, eng, same, nil); !slices.Equal(got, want) {
					t.Errorf("%s\n got %v\nwant %v", q, got, want)
				}
				if got, want := productPlan(t, eng, q), productPlan(t, eng, same); got != want {
					t.Errorf("%s: plan %s, want %s", q, got, want)
				}
			}
		})
	}
	// Both answers occur, so the comparisons above can fail.
	for _, call := range []string{"exists(v.p)", "exists((v)-->())"} {
		if got := productRows(t, eng, "MATCH (v) RETURN DISTINCT "+call+" AS e ORDER BY e", nil); !slices.Equal(got, []string{"false", "true"}) {
			t.Errorf("%s answers %v, want false and true", call, got)
		}
	}
}

// TestExistsFunction_Pattern compares exists(pattern) with the pattern itself in a
// WHERE, and checks a null start and the values openCypher 9 gives.
func TestExistsFunction_Pattern(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := existsEngine(t, env.Rand(), 16)
	for _, pattern := range []string{"(v)-[:R]->()", "(v)<--(:A)", "(v)--({p: 1})"} {
		got := productRows(t, eng, "MATCH (v) WHERE exists("+pattern+") RETURN v.i AS i ORDER BY i", nil)
		want := productRows(t, eng, "MATCH (v) WHERE "+pattern+" RETURN v.i AS i ORDER BY i", nil)
		if !slices.Equal(got, want) {
			t.Errorf("exists(%s): got %v, want %v", pattern, got, want)
		}
	}
	for q, want := range map[string]string{
		"WITH {a: 1, b: null} AS m RETURN exists(m.a), exists(m.b), exists(m.c)": "true|false|false",
		"OPTIONAL MATCH (v:Missing) RETURN exists(v.p)":                          "false",
		"RETURN [x IN [{a: 1}, {b: 1}] | exists(x.a)]":                           "[true, false]",
	} {
		if got := productRows(t, eng, q, nil); !slices.Equal(got, []string{want}) {
			t.Errorf("%s = %v, want %s", q, got, want)
		}
	}
}

// TestExistsFunction_Refused requires a compile-time error, before any row is
// read: the graph is empty.
func TestExistsFunction_Refused(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	for _, call := range []string{
		"exists()", "exists(n)", "exists((n))", "exists(1)", "exists(null)", "exists($p)", "exists([n.p])",
		"exists(n.p, n.q)", "exists(DISTINCT n.p)", "exists(n['p'])", "exists(n.p = 1)", "exists(n.p.q)", "exists({p: 1}.p)",
		"exists(exists(n.p))", "exists(NOT (n)-->())", "exists(missing.p)", "exists((n)-->(m))", "exists((n)-[r]->())", "exists((missing)-->())",
	} {
		for _, q := range []string{"MATCH (n) WHERE " + call + " RETURN n", "MATCH (n) RETURN " + call + " AS e"} {
			res, err := eng.RunAny(context.Background(), q, map[string]any{"p": 1})
			if err == nil {
				t.Errorf("%s compiles, want an error", q)
				_ = res.Close() // the test has failed already
			}
		}
	}
	_, err := parser.Parse("MATCH (n) RETURN exists(n)")
	var se *parser.SemaError
	if !errors.As(err, &se) || !strings.Contains(err.Error(), "InvalidArgumentType: exists()") {
		t.Errorf("exists(n): error %v, want a SemaError that names the argument", err)
	}
}

// TestExistsFunction_Text checks the default column name and that the printed
// statement parses to the same text.
func TestExistsFunction_Text(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "CREATE (:A {p: 1})-[:R]->(:B)")
	const q = "MATCH (n) RETURN exists(n.p), exists( (n)-[:R]->() )"
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	cols := res.Columns()
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"exists(n.p)", "exists( (n)-[:R]->() )"}; !slices.Equal(cols, want) {
		t.Errorf("columns %q, want %q", cols, want)
	}
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	text := ast.Print(tree)
	for _, s := range []string{text, tree.String()} {
		if !strings.Contains(s, "exists((n)-[:R]->())") {
			t.Errorf("printed as %s, want the call", s)
		}
	}
	again, err := parser.Parse(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	if got := ast.Print(again); got != text {
		t.Errorf("printed as %s, then as %s", text, got)
	}
}
