package cyphereq_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// Workload sizes of the relations.
const (
	relGraphs      = 4  // the last of each four is the joins graph
	relStatements  = 14 // per graph
	joinStatements = 4  // on the joins graph, whose rows are many
	relMaxRows     = 5000
	relTimeout     = time.Second      // a slower statement is left out
	relReported    = 8                // distinct failures reported
	relShrinkTime  = 30 * time.Second // for one failure
)

// variant is a statement, or several whose rows are taken together, that must
// return the rows of the original one.
type variant struct {
	stmts []*stmt
	pool  bool // print with names from the pool
	// truth marks a last column that keeps a row only when it is true; drop marks
	// a last column that the original does not have.
	truth, drop bool
}

func one(s *stmt) *variant { return &variant{stmts: []*stmt{s}} }

// relation builds a variant of a copy of s, or nil when s has no place for it.
type relation struct {
	name  string
	build func(r *rand.Rand, s *stmt) *variant
}

// relations state equivalences of openCypher 9. Each holds under the conditions
// its function checks.
var relations = []relation{
	{"rename", func(_ *rand.Rand, s *stmt) *variant { return &variant{stmts: []*stmt{s}, pool: true} }},
	{"bound-relationship", boundRelationship},
	{"property-map", propertyMap},
	{"fixed-lengths", fixedLengths},
	{"reverse", reversePath},
	{"comma-order", commaOrder},
	{"barrier", barrier},
	{"where-barrier", whereBarrier},
	{"where-truth", whereTruth},
	{"null-test", nullTest},
	{"extra-column", extraColumn},
}

// place is a pattern with the predicate beside it: a MATCH, an OPTIONAL MATCH, a
// pattern comprehension or a subquery.
type place struct {
	pats  *[]*pathPat
	where **ex
}

func places(s *stmt) []place {
	var out []place
	var inEx func(e *ex)
	inPats := func(ps []*pathPat) {
		for _, p := range ps {
			for _, n := range p.nodes {
				for _, q := range n.props {
					inEx(q.e)
				}
			}
			for _, r := range p.rels {
				for _, q := range r.props {
					inEx(q.e)
				}
			}
		}
	}
	inEx = func(e *ex) {
		if e == nil {
			return
		}
		if len(e.pats) > 0 {
			out = append(out, place{&e.pats, &e.pred})
			inPats(e.pats)
		}
		for _, x := range append([]*ex{e.src, e.pred, e.proj}, e.a...) {
			inEx(x)
		}
	}
	for _, c := range s.clauses {
		if len(c.pats) > 0 {
			out = append(out, place{&c.pats, &c.where})
			inPats(c.pats)
		}
		inEx(c.src)
		inEx(c.where)
		for _, it := range c.items {
			inEx(it.e)
		}
		for _, k := range c.order {
			inEx(k.e)
		}
	}
	return out
}

// choose runs one of the edits, at random; nil when there is none.
func choose(r *rand.Rand, s *stmt, edits []func()) *variant {
	if len(edits) == 0 {
		return nil
	}
	testfw.Pick(r, edits)()
	return one(s)
}

// boundRelationship: a pattern over a relationship that is already bound matches
// what the pattern over a fresh one does WHERE the two are equal. The other
// relationships of the pattern differ from it either way.
func boundRelationship(r *rand.Rand, s *stmt) *variant {
	var edits []func()
	for _, pl := range places(s) {
		for _, p := range *pl.pats {
			for _, rel := range p.rels {
				if rel.bound {
					edits = append(edits, func() {
						old := rel.b
						rel.b, rel.bound = &bind{relBind}, false
						*pl.where = conj(*pl.where, binary(ref(rel.b), "=", ref(old)))
					})
				}
			}
		}
	}
	return choose(r, s, edits)
}

// propertyMap: a property map is a WHERE on the properties, beside the pattern;
// that of a variable-length pattern holds for each relationship.
func propertyMap(r *rand.Rand, s *stmt) *variant {
	var edits []func()
	move := func(pl place, props *[]propEq, b **bind, kind bindKind) {
		edits = append(edits, func() {
			if *b == nil {
				*b = &bind{kind}
			}
			for _, q := range *props {
				e := binary(prop(*b, q.key), "=", q.e)
				if kind == relsBind {
					x := &bind{relBind}
					e = &ex{op: "quant", s: "all", local: x, src: ref(*b), pred: binary(prop(x, q.key), "=", q.e)}
				}
				*pl.where = conj(*pl.where, e)
			}
			*props = nil
		})
	}
	for _, pl := range places(s) {
		for _, p := range *pl.pats {
			for _, n := range p.nodes {
				if len(n.props) > 0 {
					move(pl, &n.props, &n.b, nodeBind)
				}
			}
			for _, rel := range p.rels {
				if len(rel.props) > 0 && rel.varlen {
					move(pl, &rel.props, &rel.b, relsBind)
				} else if len(rel.props) > 0 {
					move(pl, &rel.props, &rel.b, relBind)
				}
			}
		}
	}
	return choose(r, s, edits)
}

// fixedLengths: a variable-length pattern gives the rows of each of its lengths,
// taken together, when nothing after it depends on all rows at once.
func fixedLengths(r *rand.Rand, s *stmt) *variant {
	type at struct{ clause, path, rel int }
	var sites []at
	for i, c := range s.clauses {
		if c.kind != matchClause || slices.ContainsFunc(s.clauses[i:], func(c *clause) bool { return !c.linear() }) {
			continue
		}
		for j, p := range c.pats {
			for k, rel := range p.rels {
				if rel.varlen && rel.b == nil {
					sites = append(sites, at{i, j, k})
				}
			}
		}
	}
	if len(sites) == 0 {
		return nil
	}
	w := testfw.Pick(r, sites)
	v := &variant{}
	rel := s.clauses[w.clause].pats[w.path].rels[w.rel]
	for n := rel.lo; n <= rel.hi; n++ {
		t := clone(s)
		p := t.clauses[w.clause].pats[w.path]
		old := p.rels[w.rel]
		if n == 0 {
			old.hi = 0 // both ends are one node: no fixed pattern says so
		} else {
			var rels []*relPat
			var nodes []*nodePat
			for i := range n {
				rels = append(rels, &relPat{typ: old.typ, dir: old.dir, props: old.props})
				if i > 0 {
					nodes = append(nodes, &nodePat{})
				}
			}
			p.rels = slices.Replace(p.rels, w.rel, w.rel+1, rels...)
			p.nodes = slices.Insert(p.nodes, w.rel+1, nodes...)
		}
		v.stmts = append(v.stmts, t)
	}
	return v
}

// reversePath: a pattern read from its other end matches the same; the lists of
// its path come out reversed.
func reversePath(r *rand.Rand, s *stmt) *variant {
	renamed := map[*bind]bool{}
	for _, c := range s.clauses {
		for _, it := range c.items {
			if it.e.op == "var" && it.b != it.e.b {
				renamed[it.e.b] = true
			}
		}
	}
	var sites []*pathPat
	for _, pl := range places(s) {
		for _, p := range *pl.pats {
			list := slices.ContainsFunc(p.rels, func(r *relPat) bool { return r.varlen && r.b != nil })
			if len(p.rels) > 0 && !list && !renamed[p.b] {
				sites = append(sites, p)
			}
		}
	}
	if len(sites) == 0 {
		return nil
	}
	p := testfw.Pick(r, sites)
	slices.Reverse(p.nodes)
	slices.Reverse(p.rels)
	for _, rel := range p.rels {
		rel.dir = -rel.dir
	}
	return one(mapStmt(s, func(e *ex) *ex {
		if p.b != nil && e.op == "fn" && (e.s == "nodes" || e.s == "relationships") && e.a[0].b == p.b {
			return call("reverse", e)
		}
		return e
	}))
}

// commaOrder: the parts of one MATCH may come in any order.
func commaOrder(r *rand.Rand, s *stmt) *variant {
	var edits []func()
	for _, c := range s.clauses {
		if len(c.pats) > 1 {
			edits = append(edits, func() { slices.Reverse(c.pats) })
		}
	}
	return choose(r, s, edits)
}

func star() *clause { return &clause{kind: withClause, star: true, skip: -1, limit: -1} }

// barrier: WITH * between two clauses passes every row and variable on.
func barrier(r *rand.Rand, s *stmt) *variant {
	at := 1 + r.IntN(len(s.clauses)-1)
	s.clauses = slices.Insert(s.clauses, at, star())
	return one(s)
}

// readsOnly reports whether the predicate of projection c reads no variable that c
// drops.
func readsOnly(c *clause, e *ex) bool {
	inside := map[*bind]bool{}
	for _, it := range c.items {
		inside[it.b] = true
	}
	visitEx(e, func(x *ex) {
		if x.local != nil {
			inside[x.local] = true
		}
		for _, p := range x.pats {
			for i, n := range p.nodes {
				if !n.bound {
					inside[n.b] = true
				}
				if i > 0 && !p.rels[i-1].bound {
					inside[p.rels[i-1].b] = true
				}
			}
		}
	})
	for b := range refs(e) {
		if !inside[b] {
			return false
		}
	}
	return true
}

// whereBarrier: the WHERE of a WITH filters the rows the WITH passes on, so it may
// stand behind a WITH * when it reads no variable the WITH drops.
func whereBarrier(r *rand.Rand, s *stmt) *variant {
	var edits []func()
	for i, c := range s.clauses {
		if c.kind == withClause && c.where != nil && readsOnly(c, c.where) {
			edits = append(edits, func() {
				b := star()
				b.where, c.where = c.where, nil
				s.clauses = slices.Insert(s.clauses, i+1, b)
			})
		}
	}
	return choose(r, s, edits)
}

// whereTruth: the rows of a WHERE are those for which the same predicate, returned
// as a column, is true. An OPTIONAL MATCH keeps its row instead.
func whereTruth(_ *rand.Rand, s *stmt) *variant {
	ret := s.ret()
	if len(s.clauses) < 2 || !ret.linear() {
		return nil
	}
	c := s.clauses[len(s.clauses)-2]
	if c.where == nil || c.kind == optionalClause || c.kind == withClause && !readsOnly(c, c.where) {
		return nil
	}
	ret.items = append(ret.items, &item{e: c.where, b: &bind{boolBind}})
	c.where, ret.order = nil, nil
	v := one(s)
	v.truth = true
	return v
}

// nullTest: a property is null when the entity has no such key, or is null itself.
func nullTest(_ *rand.Rand, s *stmt) *variant {
	n := 0
	out := mapStmt(s, func(e *ex) *ex {
		if (e.op != "null" && e.op != "notnull") || e.a[0].op != "prop" {
			return e
		}
		n++
		entity := e.a[0].a[0]
		has := binary(lit("'"+e.a[0].s+"'"), "IN", call("keys", entity))
		if e.op == "null" {
			return binary(unary("null", entity), "OR", unary("not", has))
		}
		return binary(unary("notnull", entity), "AND", has)
	})
	if n == 0 {
		return nil
	}
	return one(out)
}

// extraColumn: one more column changes no other one.
func extraColumn(r *rand.Rand, s *stmt) *variant {
	ret := s.ret()
	if ret.distinct || ret.aggregates() {
		return nil
	}
	_, p, err := text(s, nil)
	if err != nil {
		return nil
	}
	var bs []*bind
	for b := range p.before {
		if b.kind == nodeBind || b.kind == relBind {
			bs = append(bs, b)
		}
	}
	if len(bs) == 0 {
		return nil
	}
	slices.SortFunc(bs, func(a, b *bind) int { return strings.Compare(p.before[a], p.before[b]) })
	ret.items = append(ret.items, &item{e: prop(testfw.Pick(r, bs), testfw.Pick(r, []string{"k", "w"})), b: &bind{valueBind}})
	v := one(s)
	v.drop = true
	return v
}

// ─── running ────────────────────────────────────────────────────────────────

// relWorld is one loaded graph, the engines over it, and what the checks know of
// it from two plain statements.
type relWorld struct {
	load    []string
	engines []engine
	ends    map[int64][2]int64 // relationship id → start and end node ids
	// mutate alters the rows of a variant (detector tests).
	mutate func(rows [][]any) [][]any
}

func newRelWorld(t *testing.T, r *rand.Rand, joins bool) *relWorld {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	w := &relWorld{load: relGraph(r, joins), ends: map[int64][2]int64{}}
	random, name := randomOptions(r)
	names := []string{"baseline", "all-on", name}
	for i, o := range []cypher.EngineOptions{baselineOptions(), allOnOptions(), random} { //nolint:gocritic // rangeValCopy: three copies
		eng := cypher.NewEngineWithOptions(g, o)
		t.Cleanup(func() {
			if err := eng.Close(); err != nil {
				t.Errorf("engine close: %v", err)
			}
		})
		w.engines = append(w.engines, engine{names[i], eng})
	}
	for _, q := range w.load {
		if _, err := runFixed(w.engines[0].eng, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rows, err := runFixed(w.engines[0].eng, "MATCH (a)-[r]->(b) RETURN id(r), id(a), id(b)")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		w.ends[row[0].(int64)] = [2]int64{row[1].(int64), row[2].(int64)}
	}
	return w
}

// answer is what an engine returned for one text.
type answer struct {
	rows [][]any
	err  error
	big  bool // too slow or too large to compare
}

func ask(eng *cypher.Engine, q string) answer {
	ctx, cancel := context.WithTimeout(context.Background(), relTimeout)
	defer cancel()
	_, rows, err := collect(eng.RunAny(ctx, q, nil))
	return answer{rows, err, timedOut(err) || len(rows) > relMaxRows}
}

// bag renders rows as a sorted list. Values compare under equivalence: which of 1
// and 1.0 stands for their group is the plan's choice.
func bag(rows [][]any) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		cells := make([]string, len(row))
		for j, c := range row {
			cells[j] = cyphergen.EquivKey(c)
		}
		out[i] = strings.Join(cells, " | ")
	}
	sort.Strings(out)
	return out
}

// checkPaths checks every path value of the rows against the graph: one node more
// than relationships, each joining its neighbours, none repeated.
func (w *relWorld) checkPaths(c *clause, rows [][]any) string {
	for col, it := range c.items {
		if !it.path {
			continue
		}
		for _, row := range rows {
			if why := w.badPath(row[col]); why != "" {
				return fmt.Sprintf("column %d holds a path that %s: %s", col, why, cyphergen.Render(row[col]))
			}
		}
	}
	return ""
}

func (w *relWorld) badPath(v any) string {
	parts, ok := v.([]any)
	if !ok || len(parts) != 3 {
		return "is no path value"
	}
	if parts[0] == nil && parts[1] == nil && parts[2] == nil {
		return "" // the null path of an OPTIONAL MATCH
	}
	length, ok0 := parts[0].(int64)
	nodes, ok1 := parts[1].([]any)
	rels, ok2 := parts[2].([]any)
	if !ok0 || !ok1 || !ok2 || int(length) != len(rels) || len(nodes) != len(rels)+1 {
		return "has a length, nodes and relationships that do not agree"
	}
	seen := map[int64]bool{}
	for i, x := range rels {
		rel, ok := x.([]any)
		if !ok || len(rel) != 3 {
			return "holds a relationship without id and ends"
		}
		id, ok := rel[0].(int64)
		ends, known := w.ends[id]
		if !ok || !known || rel[1] != ends[0] || rel[2] != ends[1] {
			return "holds a relationship the graph does not have"
		}
		if seen[id] {
			return "repeats a relationship"
		}
		seen[id] = true
		if a, b := nodes[i], nodes[i+1]; (a != ends[0] || b != ends[1]) && (a != ends[1] || b != ends[0]) {
			return "does not join its nodes"
		}
	}
	return ""
}

// failure is a relation that does not hold.
type failure struct {
	relation  string
	stmt      *stmt
	query     string
	variant   []string
	got, want string
	engine    string
}

func (f *failure) String() string {
	return fmt.Sprintf("relation %s, engine %s\n  %s\n  returns %s\n  %s\n  returns %s", f.relation, f.engine, f.query, f.want, strings.Join(f.variant, "\n  UNION ALL "), f.got)
}

func show(a []string, err error) string {
	if err != nil {
		return "error " + err.Error()
	}
	if len(a) > 8 {
		return fmt.Sprintf("%d rows %q …", len(a), a[:8])
	}
	return fmt.Sprintf("%d rows %q", len(a), a)
}

// original is a statement with its text, plan and answer on one engine, which every
// relation is compared with.
type original struct {
	s       *stmt
	q, plan string
	answer
}

// original runs s; nil when it cannot be printed or compared.
func (w *relWorld) original(e engine, s *stmt) *original {
	q, _, err := text(s, nil)
	if err != nil {
		return nil
	}
	o := &original{s: s, q: q, answer: ask(e.eng, q)}
	if o.big {
		return nil
	}
	o.plan = w.plan(e, q)
	return o
}

// try applies rel to the statement of o and compares. planned reports whether the
// variant has another plan.
func (w *relWorld) try(e engine, rel *relation, r *rand.Rand, o *original) (f *failure, applied, planned bool) {
	s := o.s
	v := rel.build(r, clone(s))
	if v == nil {
		return nil, false, false
	}
	var names *rand.Rand
	if v.pool {
		names = r
	}
	texts := make([]string, len(v.stmts))
	var err error
	for i, t := range v.stmts {
		if texts[i], _, err = text(t, names); err != nil {
			return nil, false, false
		}
	}
	base := o.answer
	f = &failure{relation: rel.name, stmt: s, query: o.q, variant: texts, engine: e.name}
	if base.err == nil {
		if why := w.checkPaths(s.ret(), base.rows); why != "" {
			f.relation, f.want, f.got, f.variant = "path", show(bag(base.rows), nil), why, nil
			return f, true, true
		}
	}
	var got answer
	for _, t := range texts {
		a := ask(e.eng, t)
		if a.big {
			return nil, false, false
		}
		if a.err != nil && got.err == nil {
			got.err = a.err
		}
		got.rows = append(got.rows, a.rows...)
	}
	if v.truth || v.drop {
		var rows [][]any
		for _, row := range got.rows {
			if last := len(row) - 1; v.drop || row[last] == true {
				rows = append(rows, row[:last])
			}
		}
		got.rows = rows
	}
	if w.mutate != nil {
		got.rows = w.mutate(got.rows)
	}
	want, have := bag(base.rows), bag(got.rows)
	if (base.err == nil) == (got.err == nil) && (base.err != nil || slices.Equal(want, have)) {
		return nil, true, len(texts) > 1 || o.plan != w.plan(e, texts[0])
	}
	f.want, f.got = show(want, base.err), show(have, got.err)
	return f, true, true
}

// plan returns the plan of q without the names of its variables.
func (w *relWorld) plan(e engine, q string) string {
	p, err := e.eng.ExplainCtx(context.Background(), q, nil)
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	word := func(c rune) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	for p != "" {
		i := strings.IndexFunc(p, word)
		if i < 0 {
			break
		}
		b.WriteString(p[:i])
		p = p[i:]
		n := strings.IndexFunc(p, func(c rune) bool { return !word(c) })
		if n < 0 {
			n = len(p)
		}
		if t := p[:n]; !slices.Contains(namePool, t) && (t[0] != 'v' || strings.Trim(t[1:], "0123456789") != "") {
			b.WriteString(t)
		}
		p = p[n:]
	}
	return strings.Join(strings.Fields(b.String()+p), " ")
}

// ─── shrinking ──────────────────────────────────────────────────────────────

// smaller returns copies of s with one part removed or simplified, the largest
// parts first. A copy that refers to a removed variable does not print, and is
// then not tried.
func smaller(s *stmt) []*stmt {
	var out []*stmt
	edit := func(f func(t *stmt)) {
		t := clone(s)
		f(t)
		out = append(out, t)
	}
	for i := range len(s.clauses) - 1 {
		edit(func(t *stmt) { t.clauses = slices.Delete(t.clauses, i, i+1) })
	}
	for i, c := range s.clauses {
		if len(c.items) > 1 {
			for j := range c.items {
				edit(func(t *stmt) { t.clauses[i].items = slices.Delete(t.clauses[i].items, j, j+1) })
			}
		}
		if len(c.pats) > 1 {
			for j := range c.pats {
				edit(func(t *stmt) { t.clauses[i].pats = slices.Delete(t.clauses[i].pats, j, j+1) })
			}
		}
		if c.where != nil {
			edit(func(t *stmt) { t.clauses[i].where = nil })
		}
		if len(c.order) > 0 && c.limit < 0 && c.skip < 0 {
			edit(func(t *stmt) { t.clauses[i].order = nil })
		}
		if c.limit >= 0 || c.skip >= 0 {
			edit(func(t *stmt) { t.clauses[i].limit, t.clauses[i].skip, t.clauses[i].order = -1, -1, nil })
		}
		if c.distinct {
			edit(func(t *stmt) { t.clauses[i].distinct = false })
		}
	}
	for i, pl := range places(s) {
		at := func(t *stmt) place { return places(t)[i] }
		if *pl.where != nil {
			edit(func(t *stmt) { *at(t).where = nil })
		}
		for j, p := range *pl.pats {
			if len(p.rels) > 0 {
				edit(func(t *stmt) { q := (*at(t).pats)[j]; q.rels, q.nodes = q.rels[1:], q.nodes[1:] })
				edit(func(t *stmt) {
					q := (*at(t).pats)[j]
					q.rels, q.nodes = q.rels[:len(q.rels)-1], q.nodes[:len(q.nodes)-1]
				})
			}
			if p.b != nil {
				edit(func(t *stmt) { (*at(t).pats)[j].b = nil })
			}
			for k, n := range p.nodes {
				if len(n.props) > 0 {
					edit(func(t *stmt) { (*at(t).pats)[j].nodes[k].props = nil })
				}
				if n.label != "" {
					edit(func(t *stmt) { (*at(t).pats)[j].nodes[k].label = "" })
				}
				if n.b != nil {
					edit(func(t *stmt) { m := (*at(t).pats)[j].nodes[k]; m.b, m.bound = nil, false })
				}
			}
			for k, rel := range p.rels {
				if len(rel.props) > 0 {
					edit(func(t *stmt) { (*at(t).pats)[j].rels[k].props = nil })
				}
				if rel.typ != "" {
					edit(func(t *stmt) { (*at(t).pats)[j].rels[k].typ = "" })
				}
				if rel.varlen {
					edit(func(t *stmt) { m := (*at(t).pats)[j].rels[k]; m.varlen, m.b = false, nil })
				}
				if rel.b != nil {
					edit(func(t *stmt) { m := (*at(t).pats)[j].rels[k]; m.b, m.bound = nil, false })
				}
				if rel.dir < 0 {
					edit(func(t *stmt) { (*at(t).pats)[j].rels[k].dir = 1 })
				}
			}
		}
	}
	// Replace an expression by one of its parts, or by 1 or true.
	n := 0
	mapStmt(s, func(e *ex) *ex { n++; return e })
	for i := range n {
		replace := func(f func(e *ex) *ex) *stmt {
			at := 0
			return mapStmt(s, func(e *ex) *ex {
				at++
				if at-1 == i {
					return f(e)
				}
				return e
			})
		}
		var target *ex
		replace(func(e *ex) *ex { target = e; return e })
		if target.keep {
			continue
		}
		switch target.op {
		case "bin":
			switch target.s {
			case "AND", "OR":
				out = append(out, replace(func(e *ex) *ex { return e.a[0] }), replace(func(e *ex) *ex { return e.a[1] }), replace(func(*ex) *ex { return lit("true") }))
			case "+", "*":
				out = append(out, replace(func(e *ex) *ex { return e.a[0] }))
			default:
				out = append(out, replace(func(*ex) *ex { return lit("true") }))
			}
		case "not":
			out = append(out, replace(func(e *ex) *ex { return e.a[0] }))
		case "null", "notnull", "quant", "exists", "label":
			out = append(out, replace(func(*ex) *ex { return lit("true") }))
		case "count", "prop", "fn", "agg":
			if target.op != "agg" && !slices.Contains([]string{"nodes", "relationships", "startNode", "endNode"}, target.s) {
				out = append(out, replace(func(*ex) *ex { return num(1) }))
			}
		case "lc", "pc":
			if target.pred != nil {
				out = append(out, replace(func(e *ex) *ex { e.pred = nil; return e }))
			}
			if target.op == "lc" && target.proj != nil {
				out = append(out, replace(func(e *ex) *ex { e.proj = nil; return e }))
			} else if target.op == "pc" && target.proj.op != "lit" {
				out = append(out, replace(func(e *ex) *ex { e.proj = num(1); return e }))
			}
		}
	}
	return out
}

func (s *stmt) hasPath() bool {
	return slices.ContainsFunc(s.ret().items, func(it *item) bool { return it.path })
}

// shrink returns the smallest statement it finds on which the relation of f still
// fails.
func (w *relWorld) shrink(e engine, rel *relation, f *failure) *failure {
	fails := func(s *stmt) *failure {
		o := w.original(e, s)
		if o == nil {
			return nil
		}
		tries := 3
		if rel.name == "rename" {
			tries = 12 // the names that show the failure may be rare
		}
		for i := range tries {
			g, _, _ := w.try(e, rel, rand.New(rand.NewPCG(uint64(i), 1)), o) //nolint:gosec // G404: reproducible test randomness
			if g != nil && g.relation == f.relation {
				return g
			}
		}
		return nil
	}
	end := time.Now().Add(relShrinkTime)
	for budget := 400; budget > 0; {
		found := false
		for _, s := range smaller(f.stmt) {
			if _, _, err := text(s, nil); err != nil || f.relation == "path" && !s.hasPath() {
				continue
			}
			budget--
			if g := fails(s); g != nil {
				f, found = g, true
				break
			}
			if budget == 0 || time.Now().After(end) {
				budget = 0
				break
			}
		}
		if !found {
			break
		}
	}
	return f
}

// shape is what tells one failure from another: the statement without its
// constants.
func (f *failure) shape() string {
	return f.relation + strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' {
			return -1
		}
		return c
	}, f.query)
}

// relStats counts, per relation, how often it applied and how often the variant
// had another plan: with one plan it can show nothing.
type relStats map[string]*[2]int

func (w *relWorld) run(t *testing.T, r *rand.Rand, n int, joins bool, st relStats, seen map[string]*failure) {
	t.Helper()
	for range n {
		s := (&relGen{r: r, joins: joins}).statement()
		e := testfw.Pick(r, w.engines)
		o := w.original(e, s)
		if o == nil {
			continue
		}
		for i := range relations {
			rel := &relations[i]
			f, applied, planned := w.try(e, rel, r, o)
			if !applied {
				continue
			}
			c := st[rel.name]
			if c == nil {
				c = new([2]int)
				st[rel.name] = c
			}
			c[0]++
			if planned {
				c[1]++
			}
			if f == nil {
				continue
			}
			f = w.shrink(e, rel, f)
			if key := f.shape(); seen[key] == nil {
				seen[key] = f
				if len(seen) <= relReported {
					t.Errorf("%v\n  on %s", f, strings.Join(w.load, "; "))
				}
			}
			break // the other relations would report the same statement
		}
	}
}

func (st relStats) String() string {
	var b strings.Builder
	for _, rel := range relations {
		if c := st[rel.name]; c != nil {
			fmt.Fprintf(&b, "\n  %-20s applied %d, other plan %d", rel.name, c[0], c[1])
		}
	}
	return b.String()
}

// TestRelations checks the relations between different statements. The duel runs
// one statement under several configurations, which share one parser, semantic
// analysis and translation, so a mistake of these is the same in all of them; two
// statements that openCypher gives the same rows reach them by different ways.
func TestRelations(t *testing.T) {
	testfw.Begin(t)
	graphs := relGraphs
	if testfw.Layer() >= testfw.Soak {
		graphs *= 50
	}
	st, seen := relStats{}, map[string]*failure{}
	ran := 0
	for i := range graphs {
		joins := i%4 == 3
		t.Run(fmt.Sprintf("graph%03d", i), func(t *testing.T) {
			ran++
			env := testfw.Begin(t)
			w := newRelWorld(t, env.Rand(), joins)
			n := relStatements
			if joins {
				n = joinStatements
			}
			w.run(t, env.Rand(), testfw.AtLeast(env.Rand(), n), joins, st, seen)
		})
	}
	t.Logf("%d distinct failures; relations:%s", len(seen), st)
	if ran < graphs || testfw.Layer() < testfw.Soak {
		// A -run pattern chose some graphs, as a REPRODUCE line does, or the
		// statements are so few that a relation may miss them all by chance.
		return
	}
	for _, rel := range relations {
		if c := st[rel.name]; c == nil || c[1] == 0 {
			t.Errorf("relation %s never applied or never changed a plan: %v", rel.name, c)
		}
	}
}

// TestRelationsApply: the generator draws statements every relation has a place in.
// The rarest applies to about one in twelve.
func TestRelationsApply(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, rel := range relations {
		applies := false
		for i := 0; i < 2000 && !applies; i++ {
			applies = rel.build(r, (&relGen{r: r}).statement()) != nil
		}
		if !applies {
			t.Errorf("relation %s applies to none of 2000 statements", rel.name)
		}
	}
}

// TestRelationsDetect: rows that are lost or repeated in the variant are reported,
// and shrunk to a statement of two clauses at most.
func TestRelationsDetect(t *testing.T) {
	env := testfw.Begin(t)
	w := newRelWorld(t, env.Rand(), false)
	b := &bind{nodeBind}
	s := &stmt{clauses: []*clause{
		{kind: matchClause, pats: []*pathPat{{nodes: []*nodePat{{b: b}}}}, where: unary("notnull", call("id", ref(b))), skip: -1, limit: -1},
		star(),
		{kind: returnClause, items: []*item{{e: ref(b), b: b}}, skip: -1, limit: -1},
	}}
	o := w.original(w.engines[0], s)
	if o == nil {
		t.Fatal("the statement of the test does not run")
	}
	for name, mutate := range map[string]func([][]any) [][]any{
		"drop":   func(rows [][]any) [][]any { return rows[1:] },
		"repeat": func(rows [][]any) [][]any { return append(rows, rows[0]) },
	} {
		w.mutate = mutate
		f, applied, _ := w.try(w.engines[0], &relations[0], env.Rand(), o)
		if !applied || f == nil {
			t.Fatalf("%s: applied %t, failure %v; want a failure", name, applied, f)
		}
		if f = w.shrink(w.engines[0], &relations[0], f); len(f.stmt.clauses) > 2 {
			t.Errorf("%s: shrunk to %s", name, f.query)
		}
	}
	w.mutate = nil
	if f, _, _ := w.try(w.engines[0], &relations[0], env.Rand(), o); f != nil {
		t.Errorf("a renamed statement is reported: %v", f)
	}
	for v, want := range map[string]any{
		"lengths": []any{int64(1), []any{int64(0)}, []any{}},
		"unknown": []any{int64(1), []any{int64(0), int64(1)}, []any{[]any{int64(-1), int64(0), int64(1)}}},
	} {
		if w.badPath(want) == "" {
			t.Errorf("a wrong path (%s) is accepted", v)
		}
	}
}
