package cyphertck_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// one scenario of a single statement.
func single(q string, want *table) *scenario {
	return &scenario{id: "test", steps: []step{{query: q, want: want}}}
}

// TestTokens checks what the tokens of a statement say of its names.
func TestTokens(t *testing.T) {
	testfw.Begin(t)
	for q, want := range map[string]string{
		"MATCH (a:L {k: b.k, m: c})-[r:T|U*1..2 {w: 1.5}]->() RETURN a.k AS x":                          "a b c r x",
		"MATCH (n) WHERE exists { (n)-->(m) WHERE n.k = m.k } RETURN n:L, count(n), date.x(y)":          "n m y",
		"MATCH (n), (m) WHERE exists { MATCH (n), (o) RETURN o, p } RETURN [x IN n.l | x] AS `a b`, $q": "n m o p x a b",
		"WITH {k: v, `odd key`: 'text (w)'} AS m // u\nRETURN m['z'], m.k /* s */":                      "v m",
	} {
		ts := lex(q)
		if join(ts) != q {
			t.Errorf("%s\nreads back as %s", q, join(ts))
		}
		if got := strings.Join(variables(ts), " "); got != want {
			t.Errorf("%s\nvariables %q, want %q", q, got, want)
		}
	}
}

// TestRewritesApply: each rewrite has a place in the statement written for it, and
// leaves the text beside.
func TestRewritesApply(t *testing.T) {
	env := testfw.Begin(t)
	ordered := &table{cols: []string{"k"}, rows: [][]string{{"1"}, {"2"}}, ordered: true}
	for name, tc := range map[string]struct {
		q    string
		want []string // the statements, spaces as one; nil: only that there is one
	}{
		"identity":           {"RETURN 1 AS k", []string{"RETURN 1 AS k"}},
		"rename":             {"MATCH (a)-->(b) RETURN a.k AS k", nil},
		"reuse-name":         {"MATCH (a) WITH a.k AS k RETURN k", []string{"MATCH (a) WITH a.k AS a RETURN a"}},
		"bound-relationship": {"MATCH ()-[r]->() MATCH (x)-[r]-() RETURN x.k AS k", []string{"MATCH ()-[r]->() MATCH (x)-[r0]-() WHERE r0 = r RETURN x.k AS k"}},
		"property-map": {"MATCH (a {k: 1, l: [b.k, 2]}) WHERE a.m OR true RETURN a.k AS k",
			[]string{"MATCH (a) WHERE (a.m OR true ) AND a.k = (1) AND a.l = ([b.k,2]) RETURN a.k AS k"}},
		"fixed-lengths": {"MATCH (a)-[:R*0..2]->(b) RETURN a.k AS k", []string{
			"MATCH (a)-[:R*0..0]->(b) RETURN a.k AS k", "MATCH (a)-[:R]->(b) RETURN a.k AS k", "MATCH (a)-[:R]->()-[:R]->(b) RETURN a.k AS k"}},
		"reverse":       {"MATCH (a:L)-[:R]->(b)<--() RETURN a.k AS k", []string{"MATCH ()-[]->(b)<-[:R]-(a:L) RETURN a.k AS k"}},
		"comma-order":   {"MATCH (a), (b) RETURN a.k AS k", []string{"MATCH (b), (a) RETURN a.k AS k"}},
		"barrier":       {"MATCH (a) RETURN a.k AS k", []string{"MATCH (a) WITH * RETURN a.k AS k"}},
		"where-barrier": {"MATCH (a) WITH a LIMIT 3 WHERE a.k > 1 RETURN a.k AS k", []string{"MATCH (a) WITH a LIMIT 3 WITH * WHERE a.k > 1 RETURN a.k AS k"}},
		"where-truth":   {"MATCH (a) WHERE a.k > 1 RETURN a.k AS k", []string{"MATCH (a) RETURN a.k AS k, (a.k > 1 ) AS truth0"}},
		"null-test":     {"MATCH (a) WHERE a.k IS NOT NULL RETURN a.k AS k", []string{"MATCH (a) WHERE (a IS NOT NULL AND 'k' IN keys(a)) RETURN a.k AS k"}},
		"parameters":    {"RETURN 1 AS k", []string{"RETURN $lit0_0 AS k"}},
		"slice":         {"MATCH (a) RETURN a.k AS k ORDER BY k", nil},
		"index":         {"MATCH (a:L) RETURN a.k AS k", []string{"MATCH (a:L) RETURN a.k AS k"}},
		"transaction":   {"RETURN 1 AS k", []string{"RETURN 1 AS k"}},
	} {
		i := slices.IndexFunc(rewrites, func(rw rewrite) bool { return rw.name == name })
		v := rewrites[i].build(newSource(env.Rand(), single(tc.q, ordered)))
		if v == nil {
			t.Errorf("%s has no place in %s", name, tc.q)
			continue
		}
		if tc.want == nil {
			continue
		}
		var got []string
		for _, q := range v.queries {
			got = append(got, strings.Join(strings.Fields(q), " "))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s of %s\n%q\nwant\n%q", name, tc.q, got, tc.want)
		}
	}
	if len(rewrites) != 16 {
		t.Errorf("%d rewrites, 16 statements here: write one for each", len(rewrites))
	}
}

// TestRewritesKeepOut: a rewrite stays out of a statement that breaks its condition.
func TestRewritesKeepOut(t *testing.T) {
	env := testfw.Begin(t)
	any2 := &table{cols: []string{"k"}, rows: [][]string{{"1"}, {"2"}}, ordered: true}
	for q, names := range map[string][]string{
		"MATCH (a) WITH a.k AS k WHERE a.l = 1 RETURN k":                {"where-barrier", "where-truth"},
		"MATCH p = (a)-[*1..2]->(b) RETURN DISTINCT p":                  {"reverse", "fixed-lengths"},
		"MATCH (a)-[r*]->({k: 1}) RETURN *":                             {"reverse", "fixed-lengths", "property-map"},
		"MATCH ()-[r]->() WITH count(*) AS c MATCH ()-[r]->() RETURN c": {"bound-relationship"},
		"WITH {k: null} AS m MATCH (a) WHERE m.k IS NULL RETURN a.k":    {"null-test", "comma-order"},
		"MATCH (a) WHERE (a)-->() RETURN a.k AS k ORDER BY a.l":         {"where-truth", "slice"},
		"MATCH (a) RETURN a.k AS k UNION MATCH (b) RETURN b.k AS k":     {"barrier", "slice"},
		"OPTIONAL MATCH (a) WHERE a.k = $k RETURN a.k AS k":             {"where-truth", "parameters"},
	} {
		for _, name := range names {
			i := slices.IndexFunc(rewrites, func(rw rewrite) bool { return rw.name == name })
			if v := rewrites[i].build(newSource(env.Rand(), single(q, any2))); v != nil {
				t.Errorf("%s of %s: %q", name, q, v.queries)
			}
		}
	}
}

// TestCells checks that both sides of a comparison come to one text.
func TestCells(t *testing.T) {
	testfw.Begin(t)
	for a, b := range map[string]string{
		"(:B:A {b: 1, a: 'x'})":  "(:A:B {a: 'x', b: 1})",
		"2e-5":                   "0.00002",
		"-0.0":                   "0.0",
		`['\'', "\\"]`[:6] + `]`: `['\'']`,
	} {
		x, err1 := parseCell(a)
		y, err2 := parseCell(b)
		if err1 != nil || err2 != nil || canon(x, false) != canon(y, false) {
			t.Errorf("%s and %s: %s, %s (%v, %v)", a, b, canon(x, false), canon(y, false), err1, err2)
		}
	}
	for _, p := range [][2]string{{"1", "1.0"}, {"'1'", "1"}, {"[:A]", "[]"}, {"<(:A)-[:R]->(:B)>", "<(:A)<-[:R]-(:B)>"}, {"[1, 2]", "[2, 1]"}} {
		x, err1 := parseCell(p[0])
		y, err2 := parseCell(p[1])
		if err1 != nil || err2 != nil || canon(x, false) == canon(y, false) {
			t.Errorf("%s and %s are one: %s (%v, %v)", p[0], p[1], canon(x, false), err1, err2)
		}
	}
}

// TestDefectsAreFound: an engine that loses, repeats or changes a row fails every
// rewrite, and the one that is right passes.
func TestDefectsAreFound(t *testing.T) {
	env := testfw.Begin(t)
	want := &table{cols: []string{"k"}, rows: [][]string{{"1"}, {"2"}, {"3"}}, ordered: true}
	s := &scenario{id: "test", steps: []step{
		{query: "CREATE (:L {k: 1})-[:R]->(:L {k: 2})-[:R]->(:L {k: 3})-[:R]->(:M)"},
		{query: "MATCH (n:L)-[r:R {l: null}]-() RETURN n.k AS k"},
		{query: "MATCH (n:L)-[r:R]->() MATCH (n)-[r]->() WITH n, r WHERE n.k > 0 AND n.k < 9 RETURN n.k AS k ORDER BY k", want: want},
	}}
	h := &harness{template: newTemplate(t, env)}
	for name, mutate := range map[string]func([][]string) [][]string{
		"none":    nil,
		"lost":    func(rows [][]string) [][]string { return rows[:max(len(rows)-1, 0)] },
		"again":   func(rows [][]string) [][]string { return append(rows, []string{"1"}) },
		"changed": func(rows [][]string) [][]string { return append([][]string{{"7"}}, rows[min(1, len(rows)):]...) },
	} {
		h.mutate = mutate
		applied := map[string]int{}
		rs := slices.DeleteFunc(slices.Clone(rewrites), func(rw rewrite) bool { return rw.name == "slice" || rw.name == "where-truth" })
		failed := h.check(t, env, s, rs, applied)
		if len(applied) < 7 {
			t.Fatalf("only %v apply", applied)
		}
		for rw := range applied {
			if _, bad := failed[rw]; bad != (mutate != nil) {
				t.Errorf("rows %s: rewrite %s fails %v: %s", name, rw, bad, failed[rw])
			}
		}
	}
}
