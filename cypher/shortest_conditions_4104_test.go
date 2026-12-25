package cypher

// shortest_conditions_4104_test.go — a shortestPath() is the shortest of the paths that
// satisfy the conditions of its MATCH, wherever these stand, and no condition of a later
// clause (rmp #4104).

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestShortestPathConditions_4104(t *testing.T) {
	testfw.Begin(t).Parallel()
	const ids = " RETURN [x IN relationships(p) | x.i]"
	const ends = "MATCH (a:A {k: 1}), (c:C) "
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `CREATE (a:A {k: 1})-[:R {i: 1, w: 0}]->(b:B {k: 2})-[:R {i: 2, w: 0}]->(c:C {k: 3}), (a)-[:R {i: 3, w: 0}]->(c), (:A {k: 4})`)
	for _, c := range []struct{ query, want string }{
		// The list of the relationships.
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE size(r) > 1" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE any(x IN r WHERE x.i = 2)" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE none(x IN r WHERE x.i = 3)" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE NOT all(x IN r WHERE x.i = 3)" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE r[0].i = 1" + ids, "[1 2]"},
		{"MATCH p = allShortestPaths((a:A)-[r*]->(c:C)) WHERE size(r) > 1" + ids, "[1 2]"},
		{"MATCH (a:A {k: 1}) OPTIONAL MATCH p = shortestPath((a)-[r*]->(c:C)) WHERE size(r) > 1" + ids, "[1 2]"},
		{"OPTIONAL MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE size(r) > 2" + ids, "null"},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE size(r) > 1 AND length(p) < 5 AND a.k = 1" + ids, "[1 2]"},
		// The map of the relationship and of the ends.
		{"MATCH p = shortestPath((a:A)-[* {w: 0}]->(c:C)) WHERE length(p) > 1" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[r* {w: 0}]->(c:C)) WHERE size(r) > 1" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C {k: length(p) + 1}))" + ids, "[1 2]"},
		// Several paths of one MATCH.
		{ends + "MATCH p = shortestPath((a)-[*]->(c)), q = shortestPath((a)-[*]->(c)) WHERE length(p) > 1 AND length(q) = 1" + ids + ", length(q)", "[1 2] | 1"},
		{ends + "MATCH q = shortestPath((a)-[*]->(c)), p = shortestPath((a)-[*]->(c)) WHERE length(p) > length(q)" + ids + ", length(q)", "[1 2] | 1"},
		{ends + "MATCH p = shortestPath((a)-[*]->(c)), (z:B)-->() WHERE z IN nodes(p)" + ids, "[1 2]"},
		{ends + "MATCH p = shortestPath((a)-[* {w: length(q) - 1}]->(c)), q = shortestPath((a)-[*]->(c)) RETURN length(p), length(q)", "1 | 1"},
		// A name bound anew is not the path.
		{ends + "MATCH p = shortestPath((a)-[*]->(c)), q = shortestPath((a)-[*]->(c)) WHERE any(q IN nodes(p) WHERE q.k = 2)" + ids + ", length(q)", "[1 2] | 1"},
		{ends + "MATCH p = shortestPath((a)-[*]->(c)), q = shortestPath((a)-[*]->(c)) WHERE reduce(q = 0, x IN nodes(p) | q + x.k) = 6" + ids + ", length(q)", "[1 2] | 1"},
		// A subquery in the condition.
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WHERE EXISTS { MATCH (b:B) WHERE b IN nodes(p) }" + ids, "[1 2]"},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WHERE COUNT { MATCH (b:B) WHERE b IN nodes(p) } = 1" + ids, "[1 2]"},
		// The WHERE of a WITH filters the path found.
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WITH p WHERE length(p) > 1" + ids, ""},
		{"MATCH p = shortestPath((a:A)-[r*]->(c:C)) WITH * WHERE size(r) > 1" + ids, ""},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WITH p, 1 AS x WHERE length(p) > 1" + ids, ""},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WITH p LIMIT 5 WHERE length(p) > 1" + ids, ""},
		{"MATCH p = shortestPath((a:A)-[*]->(c:C)) WHERE length(p) > 1 WITH p WHERE length(p) > 1" + ids, "[1 2]"},
		{"MATCH (a:A), (c:C) OPTIONAL MATCH p = shortestPath((a)-[*]->(c)) WITH a, p WHERE p IS NOT NULL RETURN a.k, length(p)", "1 | 1"},
		{"MATCH (a:A), (c:C) OPTIONAL MATCH p = shortestPath((a)-[*]->(c)) WITH a, p WHERE p IS NULL RETURN a.k, length(p)", "4 | null"},
		{"MATCH (a:A), (c:C) OPTIONAL MATCH p = shortestPath((a)-[*]->(c)) WITH a, p WHERE length(p) = 1 RETURN a.k", "1"},
	} {
		if got, _ := pmRun(t, e, c.query); strings.Join(got, ";") != c.want {
			t.Errorf("%s\n got %v\nwant %s", c.query, got, c.want)
		}
	}
	runWrite(t, e, "MATCH p = shortestPath((a:A)-[r*]->(c:C)) WHERE size(r) > 1 DETACH DELETE p")
	if got, _ := pmRun(t, e, "MATCH (n) RETURN n.k"); !slices.Equal(got, []string{"4"}) {
		t.Errorf("DETACH DELETE p left %v, want the node 4 alone", got)
	}
}

// Random statements give the paths of a brute-force search: conditions on the path, its
// list, its elements and its ends, one or two paths, OPTIONAL MATCH, a WITH after it.
func TestShortestPaths_AgreeWithModel(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	var rows, longer, deleted int
	for range testfw.AtLeast(rnd, 4) {
		e := NewEngine(lpgtest.StringFloat64(t))
		m := newPMGraph(rnd, 3+rnd.IntN(3), 4+rnd.IntN(4))
		runWrite(t, e, m.create())
		for range 60 {
			g := &hintGen{r: rnd, m: m, kinds: map[string]pmKind{}}
			var clauses []*pmClause
			first := &pmClause{paths: []*pmPath{{head: g.node()}, {head: g.node()}}}
			var known []string
			if rnd.IntN(2) == 0 {
				clauses = append(clauses, first)
				known = first.vars()
			}
			end := func() pmNodePat {
				if len(known) > 0 && rnd.IntN(4) > 0 {
					return pmNodePat{name: testfw.Pick(rnd, known)}
				}
				return g.node()
			}
			c := &pmClause{optional: rnd.IntN(3) == 0}
			if rnd.IntN(4) == 0 {
				p := g.path(nil)
				p.hops = p.hops[:1]
				c.paths = append(c.paths, p)
			}
			var single []string
			for range 1 + rnd.IntN(2) {
				h := pmHop{dir: rnd.IntN(3) - 1, varLen: rnd.IntN(8) > 0, lo: rnd.IntN(2), hi: rnd.IntN(5) - 1, to: end()}
				if h.hi == 0 {
					h.hi = -1
				}
				if !h.varLen {
					h.lo, h.hi = 0, 0
				}
				if rnd.IntN(3) == 0 {
					h.typ = "R"
				}
				if rnd.IntN(4) == 0 {
					w := rnd.IntN(3)
					h.w = &w
				}
				if rnd.IntN(2) == 0 && h.varLen {
					h.name = g.name("r", pmListKind)
				}
				p := &pmPath{name: g.name("p", pmPathKind), head: end(), hops: []pmHop{h},
					shortest: testfw.Pick(rnd, []string{"shortestPath", "allShortestPaths"})}
				if p.shortest == "shortestPath" {
					single = append(single, p.name)
					if h.name != "" {
						single = append(single, h.name)
					}
				}
				c.paths = append(c.paths, p)
				known = slices.DeleteFunc(append(known, p.head.name, h.to.name), func(s string) bool { return s == "" })
			}
			testfw.Shuffle(rnd, c.paths)
			for _, v := range c.vars() {
				if k := g.kinds[v]; rnd.IntN(3) == 0 || k != pmNodeKind && k != pmRelKind && rnd.IntN(3) == 0 {
					c.where = append(c.where, m.condOn(rnd, v, k, rnd.IntN(3)))
				}
			}
			var both []string
			for _, p := range c.paths {
				if p.shortest != "" {
					both = append(both, p.name)
				}
			}
			if len(both) == 2 && rnd.IntN(3) == 0 {
				x, y := both[0], both[1]
				c.where = append(c.where, pmCond{text: fmt.Sprintf("length(%s) > length(%s)", x, y), vars: both, holds: func(e pmEnv) bool {
					return e[x].kind != pmNull && e[y].kind != pmNull && len(e[x].rels) > len(e[y].rels)
				}})
			}
			testfw.Shuffle(rnd, c.where)
			clauses = append(clauses, c)

			var vs []string
			for _, k := range clauses {
				vs = append(vs, k.vars()...)
			}
			slices.Sort(vs)
			vs = slices.Compact(vs)
			stmt := ""
			for _, k := range clauses {
				stmt += k.text("")
			}
			// A shortestPath() may choose any of the paths of the least length, so a
			// condition after it reads the length alone.
			var after []pmCond
			if rnd.IntN(3) == 0 {
				stmt += " WITH *"
				p, n := testfw.Pick(rnd, both), rnd.IntN(3)
				after = append(after, testfw.Pick(rnd, []pmCond{
					{text: fmt.Sprintf("length(%s) > %d", p, n), holds: func(e pmEnv) bool { return e[p].kind != pmNull && len(e[p].rels) > n }},
					{text: p + " IS NOT NULL", holds: func(e pmEnv) bool { return e[p].kind != pmNull }},
					{text: p + " IS NULL", holds: func(e pmEnv) bool { return e[p].kind == pmNull }},
				}))
				stmt += pmWhere(after)
			}
			model := func(ties bool) []pmEnv {
				m.ties = ties
				out := []pmEnv{{}}
				for _, k := range clauses {
					out = m.match(k, out)
				}
				return slices.DeleteFunc(out, func(e pmEnv) bool { return !pmHolds(after, e) })
			}
			lengths := func(row string) string { return pmLengths(row, vs, g.kinds, single) }
			want, may := pmRows(vs, g.kinds, model(false)), pmRows(vs, g.kinds, model(true))
			q := strings.TrimSpace(stmt + " RETURN " + pmReturn(vs, g.kinds))
			got, _ := pmRun(t, e, q)
			gotLen, wantLen := make([]string, len(got)), make([]string, len(want))
			for i, r := range got {
				gotLen[i] = lengths(r)
				if _, ok := slices.BinarySearch(may, r); !ok {
					t.Fatalf("graph: %s\n%s\n gave %s\nnot in %v", m.create(), q, r, may)
				}
			}
			for i, r := range want {
				wantLen[i] = lengths(r)
			}
			slices.Sort(gotLen)
			slices.Sort(wantLen)
			if !slices.Equal(gotLen, wantLen) {
				t.Fatalf("graph: %s\n%s\n got %d rows %v\nwant %d rows %v", m.create(), q, len(got), got, len(want), want)
			}
			rows += len(want)
			free := &pmClause{optional: c.optional, paths: c.paths}
			for _, x := range m.match(free, []pmEnv{{}}) {
				if len(c.where) > 0 && x[both[0]].kind != pmNull {
					longer++
					break
				}
			}
			if len(single) > 0 || len(want) == 0 {
				continue
			}
			runWrite(t, e, strings.TrimSpace(stmt+" DETACH DELETE "+both[0]))
			gone := map[int]bool{}
			for _, x := range model(true) {
				for _, n := range x[both[0]].nodes {
					gone[n] = true
				}
			}
			var left []string
			for i := range m.nodes {
				if !gone[i] {
					left = append(left, fmt.Sprint(i))
				}
			}
			if after, _ := pmRun(t, e, "MATCH (n) RETURN n.i"); !slices.Equal(after, left) {
				t.Fatalf("graph: %s\n%s DETACH DELETE %s\nleft the nodes %v, want %v", m.create(), stmt, both[0], after, left)
			}
			deleted += len(gone)
			runWrite(t, e, "MATCH (n) DETACH DELETE n")
			runWrite(t, e, m.create())
		}
	}
	if rows < 100 || longer < 20 || deleted == 0 {
		t.Errorf("%d rows, %d statements with conditions, %d nodes deleted: the comparison proves too little", rows, longer, deleted)
	}
}

// pmLengths returns row with the lists of the variables single as their lengths.
func pmLengths(row string, vs []string, kinds map[string]pmKind, single []string) string {
	cells := strings.Split(row, " | ")
	i := 0
	for _, v := range vs {
		n := 1
		if kinds[v] == pmPathKind {
			n = 2
		}
		if slices.Contains(single, v) {
			for k := i; k < i+n; k++ {
				if cells[k] != "null" {
					cells[k] = fmt.Sprint(len(strings.Fields(strings.Trim(cells[k], "[]"))))
				}
			}
		}
		i += n
	}
	return strings.Join(cells, " | ")
}

// A shortestPath() in the body of a subquery is searched under the conditions of its
// MATCH too. The parser does not mark such a path as shortest, so the test does.
func TestShortestPathConditionsInSubquery_4104(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `CREATE (a:A {k: 1})-[:R]->(:B)-[:R]->(c:C), (a)-[:R]->(c)`)
	for body, want := range map[string]string{
		"p = shortestPath((a)-[r*]->(c)) WHERE size(r) >= a.k":                                                     "[1]",
		"p = shortestPath((a)-[r*]->(c)) WHERE size(r) > a.k":                                                      "[2]",
		"p = shortestPath((a)-[r*]->(c)) WHERE length(p) > a.k AND a.k = a.k":                                      "[2]",
		"p = shortestPath((a)-[*]->(c)), q = shortestPath((a)-[*]->(c)) WHERE length(p) > a.k AND length(q) = a.k": "[2]",
		"p = shortestPath((a)-[*]->(c)) WITH a, p WHERE length(p) > a.k":                                           "[]",
	} {
		q := "MATCH (a:A)-->(c:C) RETURN COLLECT { MATCH " + body + " RETURN length(p) } AS l"
		entry, err := e.compilePlanCacheEntry(q)
		if err != nil {
			t.Fatal(err)
		}
		marked := 0
		findPlanNode(entry.plan, func(p ir.LogicalPlan) bool {
			pr, ok := p.(*ir.Projection)
			for i := 0; ok && i < len(pr.Items); i++ {
				for n := range ast.Walk(pr.Items[i].Expr) {
					if pp, isPath := n.(*ast.PathPattern); isPath && pp.Variable != nil {
						pp.Shortest = ast.ShortestSingle
						marked++
					}
				}
			}
			return false
		})
		if marked == 0 {
			t.Fatalf("%s: no path in the plan", q)
		}
		if got, _ := pmRun(t, e, q); !slices.Equal(got, []string{want}) {
			t.Errorf("%s\n got %v\nwant %s", q, got, want)
		}
	}
}
