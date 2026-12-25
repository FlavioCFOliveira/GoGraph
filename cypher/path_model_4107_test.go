package cypher

// path_model_4107_test.go — a brute-force matcher for the patterns of a MATCH, written
// from openCypher 9 (Patterns, Uniqueness), against which the tests of named paths under
// hints (rmp #4107) and of shortest paths (rmp #4104) compare the engine.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

type pmNode struct {
	labels string // some of A, B, C
	v      int
}

type pmRel struct {
	typ      string // R or S
	src, dst int
	w        int
}

// pmGraph is a small multigraph with loops. An entity is its index, which it holds as
// the property i.
type pmGraph struct {
	nodes []pmNode
	rels  []pmRel
	// ties makes shortestPath() give every path it may choose, not the first.
	ties bool
}

func newPMGraph(r *rand.Rand, nodes, rels int) *pmGraph {
	g := &pmGraph{}
	for range nodes {
		g.nodes = append(g.nodes, pmNode{labels: testfw.Pick(r, []string{"A", "B", "C", "AB", "BC", "A", "B"}), v: r.IntN(3)})
	}
	for range rels {
		g.rels = append(g.rels, pmRel{typ: testfw.Pick(r, []string{"R", "R", "S"}), src: r.IntN(nodes), dst: r.IntN(nodes), w: r.IntN(3)})
	}
	return g
}

// create returns the statement that makes g in an empty store.
func (g *pmGraph) create() string {
	parts := make([]string, 0, len(g.nodes)+len(g.rels))
	for i, n := range g.nodes {
		parts = append(parts, fmt.Sprintf("(x%d:%s {i: %d, v: %d})", i, strings.Join(strings.Split(n.labels, ""), ":"), i, n.v))
	}
	for i, r := range g.rels {
		parts = append(parts, fmt.Sprintf("(x%d)-[:%s {i: %d, w: %d}]->(x%d)", r.src, r.typ, i, r.w, r.dst))
	}
	return "CREATE " + strings.Join(parts, ", ")
}

type pmKind int

const (
	pmNull pmKind = iota
	pmNodeKind
	pmRelKind
	pmListKind // the relationships of a variable-length hop
	pmPathKind
)

// pmVal is the value of a variable: one node, one relationship, a list, or a path.
type pmVal struct {
	kind        pmKind
	nodes, rels []int
}

type pmEnv map[string]pmVal

func (e pmEnv) with(name string, v pmVal) pmEnv {
	if name == "" {
		return e
	}
	out := pmEnv{name: v}
	for k, x := range e {
		if k != name {
			out[k] = x
		}
	}
	return out
}

type pmNodePat struct {
	name, label string
	v           *int
}

func (n pmNodePat) String() string {
	s := n.name
	if n.label != "" {
		s += ":" + n.label
	}
	if n.v != nil {
		s += fmt.Sprintf(" {v: %d}", *n.v)
	}
	return "(" + s + ")"
}

type pmHop struct {
	name, typ string
	dir       int // 1 out, -1 in, 0 both
	w         *int
	// varLen is a hop of lo to hi relationships, hi < 0 for no bound.
	varLen bool
	lo, hi int
	to     pmNodePat
}

func (h pmHop) String() string {
	s := h.name
	if h.typ != "" {
		s += ":" + h.typ
	}
	if h.varLen {
		s += "*" + strconv.Itoa(h.lo) + ".."
		if h.hi >= 0 {
			s += strconv.Itoa(h.hi)
		}
	}
	if h.w != nil {
		s += fmt.Sprintf(" {w: %d}", *h.w)
	}
	return map[int]string{1: "-[" + s + "]->", -1: "<-[" + s + "]-", 0: "-[" + s + "]-"}[h.dir] + h.to.String()
}

type pmPath struct {
	name string
	head pmNodePat
	hops []pmHop
	// shortest is shortestPath or allShortestPaths, for a path of one hop, or "".
	shortest string
}

func (p *pmPath) String() string {
	s := p.head.String()
	for _, h := range p.hops {
		s += h.String()
	}
	if p.shortest != "" {
		s = p.shortest + "(" + s + ")"
	}
	if p.name != "" {
		s = p.name + " = " + s
	}
	return s
}

// vars returns the names p binds, nodes and relationships in pattern order, then p's.
func (p *pmPath) vars() []string {
	out := append(make([]string, 0, 2+2*len(p.hops)), p.head.name)
	for _, h := range p.hops {
		out = append(out, h.name, h.to.name)
	}
	out = append(out, p.name)
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

// pmCond is a condition: its text and whether it is true in an environment.
type pmCond struct {
	text  string
	vars  []string // the variables it reads
	holds func(pmEnv) bool
}

// pmClause is a MATCH.
type pmClause struct {
	optional bool
	paths    []*pmPath
	where    []pmCond
}

func (c *pmClause) text(hints string) string {
	s := " MATCH "
	if c.optional {
		s = " OPTIONAL MATCH "
	}
	for i, p := range c.paths {
		if i > 0 {
			s += ", "
		}
		s += p.String()
	}
	return s + hints + pmWhere(c.where)
}

func pmWhere(cs []pmCond) string {
	s := ""
	for i, c := range cs {
		s += map[bool]string{true: " WHERE ", false: " AND "}[i == 0] + c.text
	}
	return s
}

func (c *pmClause) vars() []string {
	var out []string
	for _, p := range c.paths {
		out = append(out, p.vars()...)
	}
	return out
}

func pmHolds(cs []pmCond, e pmEnv) bool {
	return !slices.ContainsFunc(cs, func(c pmCond) bool { return !c.holds(e) })
}

// match returns the rows c makes of the rows in.
func (g *pmGraph) match(c *pmClause, in []pmEnv) []pmEnv {
	var out []pmEnv
	for _, e := range in {
		n := len(out)
		paths, conds, rest := c.searches()
		g.matchPaths(paths, conds, e, make([]bool, len(g.rels)), func(m pmEnv) {
			if pmHolds(rest, m) {
				out = append(out, m)
			}
		})
		if len(out) == n && c.optional {
			for _, v := range c.vars() {
				if _, bound := e[v]; !bound {
					e = e.with(v, pmVal{})
				}
			}
			out = append(out, e)
		}
	}
	return out
}

// searches returns the paths of c with the shortest paths last, the conditions each of
// those is searched under, which are the ones that read it and no later one, and the
// other conditions.
func (c *pmClause) searches() (paths []*pmPath, conds map[*pmPath][]pmCond, rest []pmCond) {
	conds, rest = map[*pmPath][]pmCond{}, slices.Clone(c.where)
	for i := len(c.paths) - 1; i >= 0; i-- {
		if p := c.paths[i]; p.shortest != "" {
			own := func(x pmCond) bool {
				return slices.Contains(x.vars, p.name) || p.hops[0].name != "" && slices.Contains(x.vars, p.hops[0].name)
			}
			for _, x := range rest {
				if own(x) {
					conds[p] = append(conds[p], x)
				}
			}
			rest = slices.DeleteFunc(rest, own)
			paths = append([]*pmPath{p}, paths...)
		}
	}
	var others []*pmPath
	for _, p := range c.paths {
		if p.shortest == "" {
			others = append(others, p)
		}
	}
	return append(others, paths...), conds, rest
}

// matchShortest yields e with every path of the least length among those of p that
// satisfy conds, for each pair of ends; one of them for shortestPath.
func (g *pmGraph) matchShortest(p *pmPath, conds []pmCond, e pmEnv, yield func(pmEnv)) {
	type pair struct{ from, to int }
	best := map[pair][]pmEnv{}
	for i := range g.nodes {
		b, ok := g.bindNode(&p.head, i, e)
		if !ok {
			continue
		}
		// The relationships of a shortest path may be those of other paths.
		g.matchHops(p, 0, b, []int{i}, nil, make([]bool, len(g.rels)), func(m pmEnv) {
			if !pmHolds(conds, m) {
				return
			}
			x := m[p.name]
			k := pair{i, x.nodes[len(x.nodes)-1]}
			if old := best[k]; len(old) == 0 || len(old[0][p.name].rels) > len(x.rels) {
				best[k] = []pmEnv{m}
			} else if len(old[0][p.name].rels) == len(x.rels) {
				best[k] = append(old, m)
			}
		})
	}
	for _, ms := range best {
		if p.shortest == "shortestPath" && !g.ties {
			ms = ms[:1]
		}
		for _, m := range ms {
			yield(m)
		}
	}
}

func (g *pmGraph) matchPaths(paths []*pmPath, conds map[*pmPath][]pmCond, e pmEnv, used []bool, yield func(pmEnv)) {
	if len(paths) == 0 {
		yield(e)
		return
	}
	p := paths[0]
	if p.shortest != "" {
		g.matchShortest(p, conds[p], e, func(m pmEnv) { g.matchPaths(paths[1:], conds, m, used, yield) })
		return
	}
	for i := range g.nodes {
		if b, ok := g.bindNode(&p.head, i, e); ok {
			g.matchHops(p, 0, b, []int{i}, nil, used, func(m pmEnv) { g.matchPaths(paths[1:], conds, m, used, yield) })
		}
	}
}

func (g *pmGraph) bindNode(n *pmNodePat, i int, e pmEnv) (pmEnv, bool) {
	if !strings.Contains(g.nodes[i].labels, n.label) || n.v != nil && g.nodes[i].v != *n.v {
		return nil, false
	}
	if b, ok := e[n.name]; ok {
		return e, b.kind == pmNodeKind && b.nodes[0] == i
	}
	return e.with(n.name, pmVal{kind: pmNodeKind, nodes: []int{i}}), true
}

// steps calls yield for every way to walk one relationship of the hop h from at.
func (g *pmGraph) steps(h *pmHop, at int, used []bool, yield func(rel, to int)) {
	for i, r := range g.rels {
		if used[i] || h.typ != "" && r.typ != h.typ || h.w != nil && r.w != *h.w {
			continue
		}
		used[i] = true
		if h.dir >= 0 && r.src == at {
			yield(i, r.dst)
		}
		if h.dir <= 0 && r.dst == at && (h.dir < 0 || r.src != at) { // a loop is matched once
			yield(i, r.src)
		}
		used[i] = false
	}
}

func (g *pmGraph) matchHops(p *pmPath, k int, e pmEnv, nodes, rels []int, used []bool, yield func(pmEnv)) {
	if k == len(p.hops) {
		yield(e.with(p.name, pmVal{kind: pmPathKind, nodes: slices.Clone(nodes), rels: slices.Clone(rels)}))
		return
	}
	h := &p.hops[k]
	from := len(rels)
	next := func(nodes, rels []int, v pmVal) {
		b, ok := g.bindNode(&h.to, nodes[len(nodes)-1], e)
		if !ok {
			return
		}
		if o, bound := e[h.name]; bound {
			if o.kind != v.kind || !slices.Equal(o.rels, v.rels) {
				return
			}
		} else {
			b = b.with(h.name, v)
		}
		g.matchHops(p, k+1, b, nodes, rels, used, yield)
	}
	if !h.varLen {
		g.steps(h, nodes[len(nodes)-1], used, func(rel, to int) {
			next(append(slices.Clone(nodes), to), append(slices.Clone(rels), rel), pmVal{kind: pmRelKind, rels: []int{rel}})
		})
		return
	}
	var walk func(nodes, rels []int)
	walk = func(nodes, rels []int) {
		n := len(rels) - from
		if n >= h.lo {
			next(nodes, rels, pmVal{kind: pmListKind, rels: slices.Clone(rels[from:])})
		}
		if n == h.hi {
			return
		}
		g.steps(h, nodes[len(nodes)-1], used, func(rel, to int) {
			walk(append(slices.Clone(nodes), to), append(slices.Clone(rels), rel))
		})
	}
	walk(nodes, rels)
}

// pmReturn returns the RETURN items that show the variables vs, whose kinds are in
// kinds, and pmRow shows the same of a row of the model.
func pmReturn(vs []string, kinds map[string]pmKind) string {
	var items []string
	for i, v := range vs {
		switch kinds[v] {
		case pmPathKind:
			items = append(items, fmt.Sprintf("[x IN nodes(%s) | x.i] AS c%d, [x IN relationships(%s) | x.i] AS d%d", v, i, v, i))
		case pmListKind:
			items = append(items, fmt.Sprintf("[x IN %s | x.i] AS c%d", v, i))
		default:
			items = append(items, fmt.Sprintf("%s.i AS c%d", v, i))
		}
	}
	return strings.Join(items, ", ")
}

func pmRow(vs []string, kinds map[string]pmKind, e pmEnv) string {
	var cells []string
	for _, v := range vs {
		x := e[v]
		switch {
		case x.kind == pmNull && kinds[v] == pmPathKind:
			cells = append(cells, "null", "null")
		case x.kind == pmNull:
			cells = append(cells, "null")
		case x.kind == pmPathKind:
			cells = append(cells, fmt.Sprint(x.nodes), fmt.Sprint(x.rels))
		case x.kind == pmListKind:
			cells = append(cells, fmt.Sprint(x.rels))
		default:
			cells = append(cells, strconv.Itoa(append(slices.Clone(x.nodes), x.rels...)[0]))
		}
	}
	return strings.Join(cells, " | ")
}

func pmRows(vs []string, kinds map[string]pmKind, es []pmEnv) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, pmRow(vs, kinds, e))
	}
	slices.Sort(out)
	return out
}

// pmCell writes a value of the engine as pmRow does.
func pmCell(v expr.Value) string {
	if v == nil || expr.IsNull(v) {
		return "null"
	}
	l, ok := v.(expr.ListValue)
	if !ok {
		return v.String()
	}
	cells := make([]string, len(l))
	for i, x := range l {
		cells[i] = pmCell(x)
	}
	return "[" + strings.Join(cells, " ") + "]"
}

// pmRun returns the sorted rows of q and the notifications of its execution.
func pmRun(t *testing.T, e *Engine, q string) ([]string, []Notification) {
	t.Helper()
	res, err := e.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	out := []string{}
	for res.Next() {
		cells := make([]string, 0, len(res.Columns()))
		for i := range res.Columns() {
			cells = append(cells, pmCell(res.ValueAt(i)))
		}
		out = append(out, strings.Join(cells, " | "))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	slices.Sort(out)
	return out, res.Notifications()
}

// condOn draws a condition on the variable v of the given kind that compares with c.
func (g *pmGraph) condOn(r *rand.Rand, v string, kind pmKind, c int) pmCond {
	cs := g.condsOn(v, kind, c)
	return cs[r.IntN(len(cs))]
}

// condsOn returns conditions on every place a variable of the given kind holds.
func (g *pmGraph) condsOn(v string, kind pmKind, c int) []pmCond {
	cond := func(text string, holds func(pmVal) bool) pmCond {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "@", v), "#", strconv.Itoa(c))
		return pmCond{text: text, vars: []string{v}, holds: func(e pmEnv) bool {
			return e[v].kind != pmNull && holds(e[v])
		}}
	}
	nodeHas := func(i int) bool { return g.nodes[i].v == c }
	relHas := func(i int) bool { return g.rels[i].w == c }
	switch kind {
	case pmNodeKind:
		return []pmCond{
			cond("@.v = #", func(x pmVal) bool { return nodeHas(x.nodes[0]) }),
			cond("@.v <> #", func(x pmVal) bool { return !nodeHas(x.nodes[0]) }),
			cond("@:B", func(x pmVal) bool { return strings.Contains(g.nodes[x.nodes[0]].labels, "B") }),
		}
	case pmRelKind:
		return []pmCond{
			cond("@.w = #", func(x pmVal) bool { return relHas(x.rels[0]) }),
			cond("@.w <> #", func(x pmVal) bool { return !relHas(x.rels[0]) }),
			cond("startNode(@).v <> #", func(x pmVal) bool { return !nodeHas(g.rels[x.rels[0]].src) }),
		}
	case pmListKind:
		return []pmCond{
			cond("size(@) > #", func(x pmVal) bool { return len(x.rels) > c }),
			cond("size(@) = #", func(x pmVal) bool { return len(x.rels) == c }),
			cond("any(x IN @ WHERE x.w = #)", func(x pmVal) bool { return slices.ContainsFunc(x.rels, relHas) }),
			cond("none(x IN @ WHERE x.w = #)", func(x pmVal) bool { return !slices.ContainsFunc(x.rels, relHas) }),
			cond("all(x IN @ WHERE x.w <> #)", func(x pmVal) bool { return !slices.ContainsFunc(x.rels, relHas) }),
			cond("@[0].w = #", func(x pmVal) bool { return len(x.rels) > 0 && relHas(x.rels[0]) }),
		}
	default:
		return []pmCond{
			cond("length(@) > #", func(x pmVal) bool { return len(x.rels) > c }),
			cond("length(@) = #", func(x pmVal) bool { return len(x.rels) == c }),
			cond("any(x IN nodes(@) WHERE x.v = #)", func(x pmVal) bool { return slices.ContainsFunc(x.nodes, nodeHas) }),
			cond("none(x IN nodes(@) WHERE x.v = #)", func(x pmVal) bool { return !slices.ContainsFunc(x.nodes, nodeHas) }),
			cond("nodes(@)[1].v = #", func(x pmVal) bool { return len(x.nodes) > 1 && nodeHas(x.nodes[1]) }),
			cond("all(x IN relationships(@) WHERE x.w <> #)", func(x pmVal) bool { return !slices.ContainsFunc(x.rels, relHas) }),
			cond("relationships(@)[-1].w = #", func(x pmVal) bool { return len(x.rels) > 0 && relHas(x.rels[len(x.rels)-1]) }),
		}
	}
}
