package cypher

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Literals of writing statements, negative numbers and floats share one plan (rmp #4248).
// In the templates below # is a number and @ is any scalar.

// writeTemplates put literals where the plan cache takes them out of a writing statement.
var writeTemplates = []string{
	"CREATE (n:T {k: @}) RETURN n.k AS v",
	"CREATE (n:T {k: @, s: @, l: [1, 2], b: true, e: 1 + 2, z: null}) RETURN n.k AS v, n.s AS w",
	"CREATE (:T {k: @})-[r:R {w: @}]->(:S {k: @}) RETURN r.w AS v",
	"CREATE (n:T {k: @, k: @}) RETURN n.k AS v",
	"MATCH (a:A) CREATE (n:T {k: @, name: a.name}) RETURN n.k AS v, n.name AS w",
	"UNWIND [1, 2, 3] AS i CREATE (n:T {k: @, i: i}) RETURN n.k AS v, n.i AS i",
	"UNWIND [1, 2] AS i FOREACH (x IN [i] | CREATE (:T {k: @, x: x}) CREATE (:S {k: @}))",
	"MERGE (n:N {k: @}) SET n.v = @ RETURN n.k AS k, n.v AS v",
	"MERGE (n:N {k: @, s: @}) ON CREATE SET n.v = @, n.c = @ ON MATCH SET n.v = @ RETURN n.v AS v, n.c AS c",
	"MERGE (a:N {k: @})-[r:R {w: @}]->(b:S {k: @}) ON MATCH SET r.v = @ RETURN r.v AS v",
	"MATCH (a:A), (b:B) MERGE (a)-[r:R {w: @}]->(b) ON CREATE SET r.v = @ RETURN r.w AS w, r.v AS v",
	"UNWIND [1, 2] AS i MERGE (n:N {k: @, i: i}) RETURN n.k AS k, n.i AS i",
	"MATCH (n:A) SET n.v = @, n.w = @ RETURN n.v AS v, n.w AS w",
	"MATCH (n:A) SET n.v = @, n.w = n.v RETURN n.w AS w",
	"MATCH (n {num: #}) SET n.v = @ SET n.v2 = @ RETURN n.v AS v",
	"MATCH (n:A)-[r:T]->() SET r.v = @ RETURN r.v AS v",
	"MATCH (n:A) SET n.v = n.num = # RETURN n.v AS v",
	"MATCH (n:N) WHERE n.k = # OR n.k = @ SET n.hit = @ RETURN count(*) AS c",
	"OPTIONAL MATCH (n:Absent) SET n.v = @ RETURN n AS v",
	// a unique value and a value of one type
	"CREATE (:U {k: @})",
	"MERGE (n:U {k: @}) RETURN n.k AS k",
	"MATCH (n:U {k: @}) SET n.k = @ RETURN n.k AS k",
	"CREATE (:Y {k: @})",
	"MERGE (n:Y {id: 1}) ON CREATE SET n.k = 1 ON MATCH SET n.k = @",
	// what stays in the text, or refuses the shape
	"MATCH (n:A) SET n += {v: @, w: #}",
	"MATCH (n:A) SET n['v'] = @ RETURN n.v AS v",
	"MATCH (n:A) SET n = @",
	"CREATE (n:T {k: @, m: {a: @}})",
	"CREATE (n:T {k: @, l: [@, null]})",
	"MERGE (n:N {k: @, z: null})",
	"CREATE (n:T {k: @}) RETURN @, n.k",
	"CREATE (n:T {k: #}) RETURN n.k = #",
	"MATCH (n:A) SET n.v = # * n.num - # RETURN n.v AS v",
}

// writeLiteral returns a random number, or any scalar literal.
func writeLiteral(r *rand.Rand, number bool) string {
	if !number && r.IntN(3) == 0 {
		return testfw.Pick(r, []string{"'a'", `"b c"`, "''", `'it\'s'`, `'back\\slash'`, `'line\nbreak'`, "'$`x`'", "'{k: 1}'", "'é'", "'1'"})
	}
	return testfw.Pick(r, []string{
		"0", "1", "2", "3", "-1", "- 2", "42", "9223372036854775807", "-9223372036854775808",
		"0.0", "-0.0", "1.0", "1.5", "-1.5", "0.1", "123456789012345678.25", "9007199254740993",
		"1e3", "0x1F", "-0x1F",
	})
}

func fillWrite(r *rand.Rand, template string) string {
	var b strings.Builder
	for _, c := range template {
		switch c {
		case '#', '@':
			b.WriteString(writeLiteral(r, c == '#'))
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// typed renders v with the type of each value, which tells 1 from 1.0.
func typed(v any) string {
	switch x := v.(type) {
	case expr.MapValue:
		parts := make([]string, 0, len(x))
		for k, e := range x {
			parts = append(parts, k+": "+typed(e))
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ", ") + "}"
	case expr.ListValue:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = typed(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprintf("%T(%v)", v, v)
}

// graphState returns every node and relationship of the graph of e, without its id.
func graphState(t testing.TB, e *Engine) string {
	t.Helper()
	all := make([]string, 0, 64)
	for _, q := range []string{
		"MATCH (n) RETURN labels(n) AS l, properties(n) AS p",
		"MATCH (a)-[r]->(b) RETURN type(r) AS l, properties(r) AS p, properties(a) AS a, properties(b) AS b",
	} {
		res, err := e.RunAny(t.Context(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var rows []string
		for res.Next() {
			rec := res.Record()
			row := ""
			for _, c := range res.Columns() {
				row += typed(rec[c]) + " | "
			}
			rows = append(rows, row)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		slices.Sort(rows)
		all = append(all, rows...)
	}
	return strings.Join(all, "\n")
}

// TestWritingLiteralsChangeNoResult_4248 runs writing statements with random literals on
// an engine that shares their plans and on one that compiles each text: the columns, the
// rows, the errors and the graph they leave are the same.
func TestWritingLiteralsChangeNoResult_4248(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	shared := map[string]bool{}
	for range testfw.AtLeast(r, 6) {
		part := NewScope(t)
		on, off := diffEngine(part, true), diffEngine(part, false)
		for _, e := range []*Engine{on, off} {
			for _, q := range []string{
				"CREATE CONSTRAINT u4248 FOR (n:U) REQUIRE n.k IS UNIQUE",
				"CREATE CONSTRAINT y4248 FOR (n:Y) REQUIRE n.k IS :: INTEGER",
			} {
				if o := litRun(t.Context(), e, q, nil); o.err != nil {
					t.Fatalf("%s: %v", q, o.err)
				}
			}
		}
		for i := range 3 * len(writeTemplates) {
			template := writeTemplates[i%len(writeTemplates)]
			q := fillWrite(r, template)
			got, okOn := diffObserve(on, q)
			want, okOff := diffObserve(off, q)
			if !okOn || !okOff {
				t.Fatalf("%s timed out", q)
			}
			if got != want {
				t.Fatalf("%s\n  shared plan: %s\n  own plan:    %s", q, got, want)
			}
			if stripped, _, ok := parser.StripLiterals(q); ok {
				if v, hit := on.cache.lookup(stripped); hit && !v.literalSensitive {
					shared[template] = true
				}
			}
			if i%8 == 0 || i == 3*len(writeTemplates)-1 {
				if got, want := graphState(t, on), graphState(t, off); got != want {
					t.Fatalf("the graphs differ after %s\n  shared plans:\n%s\n  own plans:\n%s", q, got, want)
				}
			}
		}
		part.End()
	}
	for _, template := range writeTemplates[:24] {
		if !shared[template] {
			t.Errorf("%s never shared a plan", template)
		}
	}
}

// TestWritingLiteralsKeepTheirErrors_4248 checks the text of errors that show a place or
// a part of the statement: the same as without the extraction, the first time and later.
func TestWritingLiteralsKeepTheirErrors_4248(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	on, off := diffEngine(t, true), diffEngine(t, false)
	params := map[string]any{"map": map[string]any{"a": int64(1)}, "nothing": nil}
	for _, q := range []string{
		"CREATE (n:T {k: 'a long text', v: 5}) RETURN m",
		"MATCH (n {num: 1}) SET n.v = -1.5, n.w = m.x",
		"MATCH (n:A) SET n = 5",
		"MATCH (n:A) SET n.v = 5, n = 'x'",
		"CREATE (n:T {k: 5, m: {a: 1}})",
		"CREATE (n:T {k: 'it\\'s', m: $map})",
		"CREATE (:T {k: 5})-[:R {w: -1.5, m: $map}]->(:T)",
		"MERGE (n:T {k: 5, m: $map})",
		"MERGE (n:T {k: 5, z: null})",
		"MERGE (n:T {k: 5, z: $nothing})",
		"MERGE (a:T {k: 5, m: $map})-[:R]->(b:T {k: 6})",
		"MERGE (a:T {k: 5})-[:R {w: 'x', m: $map}]->(b:T {k: 6})",
		"MATCH (a:A), (b:B) MERGE (a)-[:R {w: 'x', m: $map}]->(b)",
		"CREATE (n:T {k: 9223372036854775808, v: 1})",
		"MATCH (n:A) SET n.v = -9223372036854775809, n.w = 1",
		"CREATE (n:T {k: 5) RETURN n",
	} {
		want := litRun(t.Context(), off, q, params)
		if want.err == nil {
			t.Fatalf("%s: no error; the case proves nothing", q)
		}
		for range 2 {
			if got := litRun(t.Context(), on, q, params); got.String() != want.String() {
				t.Errorf("%s\n  extraction on:  %v\n  extraction off: %v", q, got, want)
			}
		}
	}
	if got, want := graphState(t, on), graphState(t, off); got != want {
		t.Errorf("the graphs differ:\n%s\n---\n%s", got, want)
	}
}

// TestSignedAndFloatLiteralsUseTheIndex_4248 checks that a negative number and a float
// that became parameters are served by the seek that serves them as literals.
func TestSignedAndFloatLiteralsUseTheIndex_4248(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	on, off := litEngine(t, true), litEngine(t, false)
	for _, e := range []*Engine{on, off} {
		for _, q := range []string{
			"UNWIND range(-1000, 1000) AS i CREATE (:V {k: i, f: i + 0.5, s: toString(i)})",
			"CREATE INDEX v_k FOR (n:V) ON (n.k) OPTIONS {indexType: 'btree'}",
			"CREATE INDEX v_f FOR (n:V) ON (n.f) OPTIONS {indexType: 'btree'}",
		} {
			if o := litRun(t.Context(), e, q, nil); o.err != nil {
				t.Fatalf("%s: %v", q, o.err)
			}
		}
	}
	for _, c := range []struct{ where, other string }{
		{"n.k = -5", "n.k = 7"},
		{"n.f = 1.5", "n.f = -3.5"},
		{"n.k < -995", "n.k < -990"},
		{"-998 >= n.k", "-997 >= n.k"},
		{"n.f > 995.5 AND n.f <= 997.5", "n.f > -4.5 AND n.f <= -2.5"},
		{"n.k IN [-1, 2]", "n.k IN [3, -4]"},
	} {
		q := func(where string) string { return "MATCH (n:V) WHERE " + where + " RETURN n.k AS k ORDER BY k" }
		_ = litRun(t.Context(), on, q(c.other), nil) // compiles the plan that q shares
		entries := on.cache.Len()
		got, want := litRun(t.Context(), on, q(c.where), nil), litRun(t.Context(), off, q(c.where), nil)
		if want.err != nil || len(want.rows) == 0 || got.String() != want.String() {
			t.Fatalf("%s\n  extraction on:  %v\n  extraction off: %v", c.where, got, want)
		}
		if n := on.cache.Len(); n != entries {
			t.Errorf("%s made a plan of its own", c.where)
		}
		for _, e := range []*Engine{on, off} {
			if plan := explainOK(t, e, q(c.where)); !strings.Contains(plan, "NodeByIndex") {
				t.Errorf("%s (extraction %v) reads no index:\n%s", c.where, !e.literalExtractionOff, plan)
			}
		}
	}
}

// TestWritingLiteralsBindOnce_4248 checks that the map of a CREATE whose literals became
// parameters is still a map of constants, which no evaluator computes for each row.
func TestWritingLiteralsBindOnce_4248(t *testing.T) {
	_ = testfw.Begin(t)
	e := litEngine(t, true)
	for i, q := range []string{
		"UNWIND range(1, 3) AS i CREATE (n:T {k: 5, s: 'a', f: -1.5}) RETURN n.k AS k",
		"UNWIND range(1, 3) AS i CREATE (n:T {k: 6, s: 'b', f: 2.5}) RETURN n.k AS k",
	} {
		o := litRun(context.Background(), e, q, nil)
		if want := strings.Repeat(fmt.Sprintf(" %d", 5+i), 3); o.err != nil || " "+strings.Join(o.rows, " ") != want {
			t.Fatalf("%s: %v, want%s", q, o, want)
		}
	}
	if n := e.cache.Len(); n != 1 {
		t.Fatalf("%d entries, want 1", n)
	}
}
