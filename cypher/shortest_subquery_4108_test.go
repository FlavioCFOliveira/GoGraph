package cypher

// shortest_subquery_4108_test.go — a shortestPath() is one wherever a MATCH may stand, and
// a path that is none stays one, whatever its name (rmp #4108). The parser took the word out
// of the text and gave it back by the name of the path, to the MATCH clauses of the outer
// query alone.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestShortestPathInSubqueries_4108(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "CREATE (a:A)-[:R]->(b:B)-[:R]->(c:C), (a)-[:R]->(c)")
	const ends = "MATCH (a:A), (c:C) "
	for _, c := range []struct{ query, want string }{
		{ends + "CALL { WITH a, c MATCH p = shortestPath((a)-[*]->(c)) RETURN count(p) AS n } RETURN n", "1"},
		{ends + "CALL { WITH a, c MATCH p = (a)-[*]->(c) RETURN count(p) AS k } CALL { WITH a, c MATCH p = shortestPath((a)-[*]->(c)) RETURN count(p) AS l } RETURN k, l", "2 | 1"},
		{"MATCH p = (a:A)-[*]->(c:C) RETURN length(p) AS l UNION ALL MATCH p = shortestPath((a:A)-[*]->(c:C)) RETURN length(p) + 10 AS l", "1;11;2"},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) RETURN length(p) + 10 AS l UNION ALL MATCH p = (a:A)-[*]->(c:C) RETURN length(p) AS l", "1;11;2"},
		{"MATCH p = (a:A)-[*]->(c:C) WITH length(p) AS k MATCH p = shortestPath((a:A)-[*]->(c:C)) RETURN k, length(p) AS l", "1 | 1;2 | 1"},
		{"MATCH p = (a:A)-[*]->(c:C) RETURN length(p) AS k, COUNT { MATCH q = shortestPath((a)-[*]->(c)) RETURN q } AS l", "1 | 1;2 | 1"},
		{ends + "RETURN COUNT { MATCH p = (a)-[*]->(c) RETURN p } AS k, COUNT { MATCH p = shortestPath((a)-[*]->(c)) RETURN p } AS l, COUNT { MATCH p = (a)-[*]->(c) RETURN p } AS m", "2 | 1 | 2"},
		{ends + "RETURN size([p = (a)-[*]->(c) | p]) AS k, COUNT { MATCH p = shortestPath((a)-[*]->(c)) RETURN p } AS l", "2 | 1"},
		{ends + "RETURN COUNT { MATCH p = shortestPath((a)-[*]->(c)) } AS k, COUNT { p = allShortestPaths((a)-[*]->(c)) } AS l, COLLECT { MATCH p = shortestPath((a)-[*]->(c)) RETURN length(p) } AS n", "1 | 1 | [1]"},
		{ends + "MATCH p = shortestPath((a)-[*]->(c)) WHERE EXISTS { MATCH q = (a)-[*2]->(c) } RETURN length(p)", "1"},
		{ends + "WHERE EXISTS { MATCH p = shortestPath((a)-[*]->(c)) WHERE length(p) = 2 } RETURN 1", "1"},
		{ends + "WHERE EXISTS { MATCH p = shortestPath((a)-[*]->(c)) WITH p WHERE length(p) = 2 RETURN p } RETURN 1", ""},
		{ends + "WHERE NOT EXISTS { MATCH p = shortestPath((c)-[*]->(a)) } RETURN 1", "1"},
		{ends + "WHERE EXISTS { p = shortestPath((a)-[*]->(c)) WHERE length(p) = 3 } RETURN 1", ""},
		{"MATCH (a:A) RETURN [(a)-->(x) | COUNT { MATCH p = shortestPath((a)-[*]->(x)) }] AS l", "[1 1]"},
		{"MATCH (a:A) RETURN [(a)-[*]->(x:C) WHERE EXISTS { MATCH p = shortestPath((x)-[*]->(a)) } | 1] AS l", "[]"},
	} {
		if got, _ := pmRun(t, e, c.query); strings.Join(got, ";") != c.want {
			t.Errorf("%s\n got %v\nwant %s", c.query, got, c.want)
		}
	}
	for query, want := range map[string]string{
		"MATCH shortestPath((a:A)-[*]->(c:C)) RETURN 1":                                   "requires a named path",
		"MATCH (a:A) RETURN COUNT { shortestPath((a)-[*]->(:C)) } AS n":                   "requires a named path",
		ends + "WHERE length(shortestPath((a)-[*]->(c))) = 1 RETURN 1":                    "shortestPath",
		ends + "RETURN [p = shortestPath((a)-[*]->(c)) | length(p)] AS l":                 `unexpected "|"`,
		ends + "RETURN COUNT { MATCH p = shortestPath((a)-->()-->(c)) } AS n":             "multi-segment",
		"MATCH p = shortestPath((a:A)-[*2..3]->(c:C)) RETURN p":                           "minimal length",
		"MATCH (a:A) RETURN COLLECT { MATCH p = shortestPath((a)-[*2..3]->()) RETURN 1 }": "minimal length",
	} {
		if res, err := e.Run(t.Context(), query, nil); err == nil {
			_ = res.Close()
			t.Errorf("%s: no error, want %q", query, want)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", query, err, want)
		}
	}
}

// Two NOT are two operators, which need a boolean and keep a null; and a pattern and a
// subquery under them are the test they were.
func TestDoubleNot_4109(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "CREATE (:A {k: 1})-[:R]->(:B {k: 2})")
	for query, want := range map[string]string{
		"RETURN NOT NOT true AS a, NOT/**/NOT false AS b, NOT NOT null AS c, NOT NOT NOT true AS d": "true | false | null | false",
		"MATCH (n) WHERE NOT NOT n.k = 1 RETURN n.k":                                                "1",
		"MATCH (n) WHERE NOT NOT (n)-->() RETURN n.k":                                               "1",
		"MATCH (n) WHERE NOT NOT NOT (n)-->() RETURN n.k":                                           "2",
		"MATCH (n) WHERE NOT NOT EXISTS { (n)-->() } RETURN n.k":                                    "1",
		"MATCH (n) WHERE NOT NOT NOT EXISTS { MATCH (n)-->() } RETURN n.k":                          "2",
		"MATCH (a)-[r* /**/ 1 /**/ .. /**/ 3]->(b) WHERE a.k - /**/ 1 = 0 RETURN b.k":               "2",
		"MATCH (n {k: - /**/ 1}) RETURN n.k":                                                        "",
		"MATCH (n {k: - /**/ - 1}) RETURN n.k":                                                      "1",
		"MATCH (n) WHERE n.k IN [- /**/ 1, 2] RETURN n.k":                                           "2",
		"MATCH (n) RETURN n.k -1 AS a, n.`k`-1 AS b, - - n.k AS c, - /**/ 9223372036854775808 AS d": "0 | 0 | 1 | -9223372036854775808;1 | 1 | 2 | -9223372036854775808",
	} {
		if got, _ := pmRun(t, e, query); strings.Join(got, ";") != want {
			t.Errorf("%s\n got %v\nwant %s", query, got, want)
		}
	}
	for _, query := range []string{"RETURN NOT NOT 'a' AS a", "RETURN NOT NOT 1 AS a", "WITH 'a' AS x RETURN NOT NOT x AS a"} {
		res, err := e.Run(t.Context(), query, nil)
		if err == nil {
			for res.Next() {
			}
			err = res.Err()
			_ = res.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "NOT") && !strings.Contains(err.Error(), "ype") {
			t.Errorf("%s: %v, want an error of its type", query, err)
		}
	}
}

// Random shortest paths in every kind of subquery and in UNION, next to an ordinary path
// of the same name, have the number and the lengths of a brute-force search.
func TestShortestPathsInSubqueries_AgreeWithModel(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	var found, less int
	for range testfw.AtLeast(rnd, 3) {
		e := NewEngine(lpgtest.StringFloat64(t))
		m := newPMGraph(rnd, 3+rnd.IntN(3), 4+rnd.IntN(4))
		runWrite(t, e, m.create())
		for range 25 {
			ends := func(names ...string) *pmClause {
				c := &pmClause{}
				for _, n := range names {
					c.paths = append(c.paths, &pmPath{head: pmNodePat{name: n, label: testfw.Pick(rnd, []string{"", "A", "B"})}})
				}
				return c
			}
			outer := ends("a", "c")
			from, to := pmNodePat{name: "a"}, pmNodePat{name: "c"}
			if rnd.IntN(4) == 0 {
				to = pmNodePat{name: "z", label: testfw.Pick(rnd, []string{"", "B"})}
			}
			if rnd.IntN(4) == 0 {
				from, to = to, from
			}
			hop := pmHop{dir: rnd.IntN(3) - 1, varLen: true, lo: rnd.IntN(2), hi: testfw.Pick(rnd, []int{-1, -1, 2, 3}), to: to}
			if rnd.IntN(3) == 0 {
				hop.typ = "R"
			}
			path := func(shortest string) *pmClause {
				return &pmClause{paths: []*pmPath{{name: "p", head: from, hops: []pmHop{hop}, shortest: shortest}}}
			}
			short, plain := path(testfw.Pick(rnd, []string{"shortestPath", "allShortestPaths"})), path("")
			if rnd.IntN(2) == 0 {
				short.where = append(short.where, m.condOn(rnd, "p", pmPathKind, rnd.IntN(3)))
			}
			if rnd.IntN(4) == 0 {
				short.where = append(short.where, m.condOn(rnd, "a", pmNodeKind, rnd.IntN(3)))
			}
			lengths := func(c *pmClause, e pmEnv) []int {
				rows := m.match(c, []pmEnv{e})
				out := make([]int, len(rows))
				for i, x := range rows {
					out[i] = len(x["p"].rels)
				}
				slices.Sort(out)
				return out
			}
			body, pattern := short.text(""), strings.TrimPrefix(short.text(""), " MATCH ")
			all := plain.text("")
			// next is a hop to the variable n, whose shortest paths to c are counted.
			next := pmClause{paths: []*pmPath{{head: pmNodePat{name: "a"}, hops: []pmHop{{dir: 1, to: pmNodePat{name: "n"}}}}}}
			away := &pmClause{paths: []*pmPath{{name: "p", head: pmNodePat{name: "n"}, hops: []pmHop{{dir: 1, varLen: true, lo: 1, hi: -1, to: pmNodePat{name: "c"}}}, shortest: "shortestPath"}}}

			items := []struct {
				text string
				want func(e pmEnv, short, plain []int) string
			}{
				{"COUNT {" + body + " }", func(_ pmEnv, s, _ []int) string { return fmt.Sprint(len(s)) }},
				{"COUNT { " + pattern + " }", func(_ pmEnv, s, _ []int) string { return fmt.Sprint(len(s)) }},
				{"COUNT {" + all + " RETURN p }", func(_ pmEnv, _, p []int) string { return fmt.Sprint(len(p)) }},
				{"COLLECT {" + body + " RETURN length(p) AS l ORDER BY l }", func(_ pmEnv, s, _ []int) string { return fmt.Sprint(s) }},
				{"COLLECT {" + all + " RETURN length(p) AS l ORDER BY l }", func(_ pmEnv, _, p []int) string { return fmt.Sprint(p) }},
				{"EXISTS {" + body + " }", func(_ pmEnv, s, _ []int) string { return fmt.Sprint(len(s) > 0) }},
				{"NOT EXISTS { " + pattern + " }", func(_ pmEnv, s, _ []int) string { return fmt.Sprint(len(s) == 0) }},
				{"size([" + strings.TrimPrefix(all, " MATCH ") + " | p])", func(_ pmEnv, _, p []int) string { return fmt.Sprint(len(p)) }},
				{"reduce(s = 0, x IN [" + next.paths[0].String() + " | COUNT {" + away.text("") + " }] | s + x)", func(e pmEnv, _, _ []int) string {
					n := 0
					for _, x := range m.match(&next, []pmEnv{e}) {
						n += len(m.match(away, []pmEnv{x}))
					}
					return fmt.Sprint(n)
				}},
			}
			testfw.Shuffle(rnd, items)
			items = items[:3]
			texts := make([]string, len(items))
			for i, it := range items {
				texts[i] = fmt.Sprintf("%s AS x%d", it.text, i)
			}
			head := strings.TrimSpace(outer.text(""))
			var filtered, each, both []string
			rows := m.match(outer, []pmEnv{{}})
			want := make([]string, 0, len(rows))
			for _, x := range rows {
				s, p := lengths(short, x), lengths(plain, x)
				row := fmt.Sprintf("%d | %d", x["a"].nodes[0], x["c"].nodes[0])
				cells := row
				for _, it := range items {
					cells += " | " + it.want(x, s, p)
				}
				want = append(want, cells)
				if len(s) > 0 {
					filtered = append(filtered, row)
				}
				for _, l := range s {
					each = append(each, fmt.Sprintf("%s | %d", row, l))
				}
				for _, l := range p {
					both = append(both, fmt.Sprintf("%s | %d", row, l))
				}
				found += len(s)
				if len(s) < len(p) {
					less++
				}
			}
			both = append(both, each...)
			const ids = " RETURN a.i AS a, c.i AS c"
			// A WITH that stands first in the body names the variables it reads.
			call := " CALL { WITH a, c" + body + " RETURN length(p) AS l }"
			union := []string{head + body + ids + ", length(p) AS l", head + all + ids + ", length(p) AS l"}
			testfw.Shuffle(rnd, union)
			for _, c := range []struct {
				query string
				want  []string
			}{
				{head + ids + ", " + strings.Join(texts, ", "), want},
				{head + " WHERE EXISTS {" + body + " }" + ids, filtered},
				{head + call + ids + ", l", each},
				{head + body + ids + ", length(p) AS l", each},
				{strings.Join(union, " UNION ALL "), both},
			} {
				got, _ := pmRun(t, e, c.query)
				slices.Sort(c.want)
				if !slices.Equal(got, c.want) {
					t.Fatalf("graph: %s\n%s\n got %d rows %v\nwant %d rows %v", m.create(), c.query, len(got), got, len(c.want), c.want)
				}
			}
		}
	}
	if found < 100 || less < 50 {
		t.Errorf("%d shortest paths, fewer than the paths for %d pairs: the comparison proves too little", found, less)
	}
}
