package cypher

// hint_paths_4107_test.go — a hint changes the walk of a pattern, never its named
// paths, its relationship lists or what a DELETE of them leaves (rmp #4107).

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The statements of the task, and the hints that must stay honoured.
func TestHintedNamedPath_4107(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "CREATE (:A {v: 7, i: 7})-[:R {i: 1}]->(:B {v: 7, i: 107})-[:R {i: 2}]->(:C {i: 207})")
	runWrite(t, e, "CREATE INDEX FOR (n:B) ON (n.v)")
	const nodes = " RETURN [x IN nodes(p) | x.i]"
	for _, c := range []struct {
		query, want string
		unused      int // hints that are not used
	}{
		{"MATCH p = (a)-->(b:B {v: 7}) USING INDEX b:B(v)" + nodes, "[7 107]", 0},
		{"MATCH p = (:A)-->(b:B {v: 7}) USING INDEX b:B(v)" + nodes, "[7 107]", 0},
		{"MATCH p = ()-->(b:B {v: 7}) USING INDEX b:B(v)" + nodes, "[7 107]", 0},
		{"MATCH p = (c)<--(b:B {v: 7}) USING INDEX b:B(v)" + nodes, "[207 107]", 0},
		{"MATCH p = (a)-[r]->(b:B) USING INDEX b:B(v) WHERE b.v = 7 RETURN startNode(r).i, [x IN relationships(p) | endNode(x).i], length(p)", "7 | [107] | 1", 1},
		{"MATCH p = (a)-->(b:B)-->(x) USING INDEX b:B(v) WHERE b.v = 7" + nodes, "[7 107 207]", 1},
		{"MATCH p = (a)-->(b:B)-->(x) USING JOIN ON b" + nodes, "[7 107 207]", 1},
		{"MATCH (a)-->(b:B)-->(x) USING JOIN ON b RETURN a.i, b.i, x.i", "7 | 107 | 207", 0},
		{"MATCH (a)-->(b:B {v: 7}), p = (b)-->(y) USING INDEX b:B(v)" + nodes, "[107 207]", 0},
		{"MATCH (a:A)-[r1:R]->(x) MATCH (c:A)-[r1:R]->(d:B)<-[r2]-(q) USING JOIN ON d RETURN c", "", 0},
		{"MATCH (a:A)-[r1:R]->(x) MATCH (c:A)-[r1:R]->(d:B)-[r2]->(q) USING JOIN ON d RETURN c.i, d.i, q.i", "7 | 107 | 207", 0},
	} {
		got, notes := pmRun(t, e, c.query)
		if strings.Join(got, ";") != c.want || len(notes) != c.unused {
			t.Errorf("%s\n got %v, %d hints not used\nwant %s, %d", c.query, got, len(notes), c.want, c.unused)
		}
	}
	runWrite(t, e, "MATCH p = (a)-->(b:B {v: 7}) USING INDEX b:B(v) DETACH DELETE p")
	if got, _ := pmRun(t, e, "MATCH (n) RETURN n.i"); !slices.Equal(got, []string{"207"}) {
		t.Errorf("DETACH DELETE p left %v, want the node 207 alone", got)
	}
}

// hintGen draws the statements of [TestHintedPaths_AgreeWithModel].
type hintGen struct {
	r     *rand.Rand
	m     *pmGraph
	kinds map[string]pmKind
	n     int
}

func (g *hintGen) name(prefix string, kind pmKind) string {
	g.n++
	s := fmt.Sprintf("%s%d", prefix, g.n)
	g.kinds[s] = kind
	return s
}

func (g *hintGen) node() pmNodePat {
	n := pmNodePat{}
	if g.r.IntN(6) > 0 {
		n.name = g.name("n", pmNodeKind)
	}
	if g.r.IntN(2) == 0 {
		n.label = testfw.Pick(g.r, []string{"A", "B", "C"})
	}
	if g.r.IntN(8) == 0 {
		v := g.r.IntN(3)
		n.v = &v
	}
	return n
}

// path draws a path of one to three hops. bound holds variables it may name again.
func (g *hintGen) path(bound map[string]pmKind) *pmPath {
	again := func(kind pmKind) string {
		var names []string
		for v, k := range bound {
			if k == kind {
				names = append(names, v)
			}
		}
		if len(names) == 0 || g.r.IntN(3) > 0 {
			return ""
		}
		slices.Sort(names)
		return testfw.Pick(g.r, names)
	}
	p := &pmPath{head: g.node()}
	if v := again(pmNodeKind); v != "" {
		p.head.name = v
	}
	named := map[string]bool{}
	for range 1 + g.r.IntN(3) {
		h := pmHop{dir: g.r.IntN(3) - 1, to: g.node()}
		if g.r.IntN(2) == 0 {
			h.typ = testfw.Pick(g.r, []string{"R", "S"})
		}
		if g.r.IntN(10) == 0 {
			w := g.r.IntN(3)
			h.w = &w
		}
		if g.r.IntN(8) == 0 {
			h.varLen, h.lo, h.hi = true, g.r.IntN(2), 1+g.r.IntN(2)
		}
		if v := again(pmRelKind); v != "" && !h.varLen && !named[v] {
			h.name = v
			named[v] = true
		} else if g.r.IntN(2) == 0 {
			h.name = g.name("r", map[bool]pmKind{false: pmRelKind, true: pmListKind}[h.varLen])
		}
		if v := again(pmNodeKind); v != "" && g.r.IntN(2) == 0 {
			h.to.name = v
		}
		p.hops = append(p.hops, h)
	}
	if g.r.IntN(4) > 0 {
		p.name = g.name("p", pmPathKind)
	}
	return p
}

// conds draws conditions on every kind of place: a node, a relationship, a list, the
// nodes and the relationships of a path.
func (g *hintGen) conds(vs []string) []pmCond {
	var out []pmCond
	for _, v := range vs {
		if g.r.IntN(8) > 0 {
			continue
		}
		out = append(out, g.m.condOn(g.r, v, g.kinds[v], g.r.IntN(3)))
	}
	return out
}

// hints draws hints on the variables c binds first.
func (g *hintGen) hints(c *pmClause, bound map[string]pmKind) string {
	var out strings.Builder
	leaf := map[string]bool{}
	fresh := func(v string) bool { _, b := bound[v]; return v != "" && !b }
	add := func(v, entity string, seek bool, prop string) {
		if !fresh(v) || leaf[v] || entity == "" || g.r.IntN(2) == 0 {
			return
		}
		leaf[v] = true
		if seek {
			fmt.Fprintf(&out, " USING INDEX %s:%s(%s)", v, entity, prop)
		} else {
			fmt.Fprintf(&out, " USING SCAN %s:%s", v, entity)
		}
	}
	sought := func(v, prop string) bool {
		return slices.ContainsFunc(c.where, func(x pmCond) bool { return strings.HasPrefix(x.text, v+"."+prop+" = ") })
	}
	for _, p := range c.paths {
		nodes := []pmNodePat{p.head}
		for i, h := range p.hops {
			if !h.varLen {
				add(h.name, h.typ, h.w != nil || sought(h.name, "w"), "w")
			}
			nodes = append(nodes, h.to)
			if i > 0 && fresh(nodes[i].name) && g.r.IntN(2) == 0 {
				fmt.Fprintf(&out, " USING JOIN ON %s", nodes[i].name)
			}
		}
		for _, n := range nodes {
			add(n.name, n.label, n.v != nil || sought(n.name, "v"), "v")
		}
	}
	return out.String()
}

// Random statements with and without hints give the rows, the paths and the deletions of
// the brute-force matcher.
func TestHintedPaths_AgreeWithModel(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	var rows, used, deleted int
	graphs := testfw.AtLeast(rnd, 4)
	for range graphs {
		e := NewEngine(lpgtest.StringFloat64(t))
		m := newPMGraph(rnd, 4+rnd.IntN(3), 6+rnd.IntN(4))
		runWrite(t, e, m.create())
		for _, ddl := range []string{
			"CREATE INDEX FOR (n:A) ON (n.v)", "CREATE INDEX FOR (n:B) ON (n.v)", "CREATE INDEX FOR (n:C) ON (n.v)",
			"CREATE INDEX FOR ()-[r:R]-() ON (r.w)", "CREATE LOOKUP INDEX FOR ()-[r]-() ON EACH type(r)",
		} {
			runWrite(t, e, ddl)
		}
		for range 60 {
			g := &hintGen{r: rnd, m: m, kinds: map[string]pmKind{}}
			model, stmt := []pmEnv{{}}, ""
			bound := map[string]pmKind{}
			bind := func(c *pmClause) {
				model = m.match(c, model)
				for _, v := range c.vars() {
					bound[v] = g.kinds[v]
				}
			}
			if rnd.IntN(2) == 0 {
				first := &pmClause{paths: []*pmPath{g.path(nil)}}
				if len(first.paths[0].hops) > 1 {
					first.paths[0].hops = first.paths[0].hops[:1]
				}
				bind(first)
				stmt = first.text("")
				if rnd.IntN(2) == 0 && len(bound) > 0 {
					stmt += " WITH *"
				}
			}
			c := &pmClause{optional: rnd.IntN(4) == 0, paths: []*pmPath{g.path(bound)}}
			if rnd.IntN(3) == 0 {
				shared := map[string]pmKind{}
				for _, v := range c.vars() {
					if g.kinds[v] == pmNodeKind {
						shared[v] = pmNodeKind
					}
				}
				q := g.path(shared)
				if len(q.hops) > 2 {
					q.hops = q.hops[:2]
				}
				c.paths = append(c.paths, q)
			}
			c.where = g.conds(c.vars())
			hints := g.hints(c, bound)
			bind(c)
			vs := make([]string, 0, len(bound))
			for v := range bound {
				vs = append(vs, v)
			}
			slices.Sort(vs)
			if len(vs) == 0 || len(model) > 1000 {
				continue
			}
			want := pmRows(vs, g.kinds, model)
			rows += len(want)
			for _, h := range []string{"", hints} {
				q := strings.TrimSpace(stmt + c.text(h) + " RETURN " + pmReturn(vs, g.kinds))
				got, notes := pmRun(t, e, q)
				if !slices.Equal(got, want) {
					t.Fatalf("graph: %s\n%s\n got %d rows %v\nwant %d rows %v", m.create(), q, len(got), got, len(want), want)
				}
				if h != "" {
					used += strings.Count(h, " USING ") - len(notes)
				}
			}
			p := c.paths[0].name
			if p == "" || len(want) == 0 || rnd.IntN(4) > 0 {
				continue
			}
			q := strings.TrimSpace(stmt + c.text(hints) + " DETACH DELETE " + p)
			runWrite(t, e, q)
			gone := map[int]bool{}
			for _, x := range model {
				for _, n := range x[p].nodes {
					gone[n] = true
				}
			}
			var left []string
			for i := range m.nodes {
				if !gone[i] {
					left = append(left, fmt.Sprint(i))
				}
			}
			if got, _ := pmRun(t, e, "MATCH (n) RETURN n.i"); !slices.Equal(got, left) {
				t.Fatalf("graph: %s\n%s\nleft the nodes %v, want %v", m.create(), q, got, left)
			}
			deleted += len(gone)
			runWrite(t, e, "MATCH (n) DETACH DELETE n")
			runWrite(t, e, m.create())
		}
	}
	if rows < 100*graphs || used < 5*graphs || deleted < graphs {
		t.Errorf("%d rows, %d hints used, %d nodes deleted: the comparison proves too little", rows, used, deleted)
	}
}
