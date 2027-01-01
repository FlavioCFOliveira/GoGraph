package cyphergen

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// scope_eval.go — the reference evaluator of the scope profile, written from
// openCypher 9: brute-force enumeration of every binding over a small graph, one
// clause at a time.
//
//   - MATCH ("MATCH", "Uniqueness"): every assignment of the pattern's elements in
//     which a relationship occurs once per clause; labels, property maps and the
//     WHERE are conditions on a complete assignment, so a property map may read
//     any variable of the clause. A variable bound before restricts the
//     assignment; one bound to null matches nothing (TCK Match7 [10], [22]).
//   - OPTIONAL MATCH: the same rows, or one row with null for the new variables.
//   - WITH and RETURN: the items see the incoming variables; ORDER BY and WHERE
//     see both the incoming and the projected ones, the projected ones first, or
//     only the projected ones after an aggregation or DISTINCT ("ORDER BY"; TCK
//     WithWhere7). ORDER BY, SKIP and LIMIT come before WHERE.
//   - A variable-length relationship bound to a list follows that list (TCK Match4
//     [8]); its property map holds for each relationship.
//   - EXISTS follows TCK ExistentialSubquery1 to 3. COUNT, CALL { } and FOREACH are
//     not in openCypher 9: they follow docs/cypher.md.
//
// A result that depends on an order openCypher leaves open is ErrUnsupported.

// scopeBag is a list whose element order openCypher does not define.
type scopeBag []any

type scopeEval struct {
	g           *ScopeGraph
	byID        map[uint64]int
	relID       map[uint64]int
	dead        map[any]bool // the deleted entities
	keep        row          // in a subquery, the outer variables
	nextID      uint64
	steps       int
	wrote       map[scopeCell]scopeWrite // what the current clause has set
	made        bool                     // the current clause, a MERGE, has created its path
	inCall      bool                     // the clause is in the body of a CALL, whose runs count as rows
	callRow     int
	row         int // the row the current clause is at
	order       int // the order in which an updating clause takes its rows; see rowAt
	readDeleted bool
	// heldDelete says that a clause ended with a deleted node that a relationship still
	// held. GoGraph refuses it there, and Neo4j only if it is so in the end (rmp #3934).
	heldDelete bool
	reached    map[string]bool // the texts of the expressions that can refuse a value and were given one
	depth      int             // of the clauses being evaluated: 1 for those of the statement
	tail       []scopeClause   // the RETURN of the statement, while the clauses before it run
}

// maxScopeSteps bounds the work of one evaluation.
const maxScopeSteps = 400_000

func (e *scopeEval) step() error {
	e.steps++
	if e.steps > maxScopeSteps {
		return fmt.Errorf("%w: too many bindings", ErrUnsupported)
	}
	return nil
}

// ScopeResult is what a statement returns and the graph it leaves.
type ScopeResult struct {
	Rows Rows
	Star bool // RETURN *: openCypher does not order the columns
	// Unreached is set when an expression that can refuse a value was given none. An
	// engine that knows the types may refuse it without a row.
	Unreached bool
	// Final is the graph after a statement that writes; Before is the graph it ran
	// over.
	Before, Final *ScopeGraph
}

// Eval evaluates the statement over g, which it does not change.
func (q *ScopeQuery) Eval(g *ScopeGraph) (*ScopeResult, error) {
	if len(q.union) > 0 {
		return q.evalUnion(g)
	}
	res, err := q.evalOrder(g, 0)
	shapes, _, _ := q.check()
	if err == nil && shapes["number-as-entity"] {
		return nil, fmt.Errorf("%w: a number as an entity, on no row", ErrUnsupported)
	}
	if !q.Writes() || err != nil && !errors.Is(err, errScopeFails) {
		return res, err
	}
	for order := 1; order < rowOrders; order++ {
		other, errOther := q.evalOrder(g, order)
		switch {
		case errOther != nil && err != nil:
			if !errors.Is(errOther, errScopeFails) {
				return nil, ErrOrderDependent
			}
		case errOther != nil || err != nil:
			return nil, ErrOrderDependent
		case res.Judge(other.Rows.Columns, other.Rows.Data, other.Final, nil) != nil:
			return nil, ErrOrderDependent
		}
	}
	return res, err
}

func (q *ScopeQuery) evalOrder(g *ScopeGraph, order int) (*ScopeResult, error) {
	e := &scopeEval{g: g, byID: map[uint64]int{}, relID: map[uint64]int{}, dead: map[any]bool{}, nextID: createdBase, order: order, reached: map[string]bool{}}
	if q.Writes() {
		e.writable()
	}
	for i := range g.Nodes {
		e.byID[g.Nodes[i].ID] = i
	}
	for i := range g.Rels {
		e.relID[g.Rels[i].ID] = i
	}
	last := len(q.clauses) - 1
	e.tail = q.clauses[last:]
	rows, err := e.clauses(q.clauses[:last], []row{{}})
	if err != nil {
		return nil, e.unlessOpen(err)
	}
	ret, ok := q.clauses[last].(*cProj)
	if !ok {
		return nil, fmt.Errorf("%w: no RETURN", ErrUnsupported)
	}
	e.tail = nil
	out, err := e.project(ret, rows)
	if err != nil {
		return nil, e.unlessOpen(err)
	}
	res := &ScopeResult{Star: ret.star, Before: g}
	res.Unreached = q.refusesUnreached(e.reached)
	res.Rows.Columns = projectedNames(ret, q)
	res.Rows.UnorderedList = make([]bool, len(res.Rows.Columns))
	for _, r := range out.rows {
		cells := make([]any, len(res.Rows.Columns))
		for i, name := range res.Rows.Columns {
			v := r[name]
			if b, isBag := v.(scopeBag); isBag {
				res.Rows.UnorderedList[i] = true
				v = []any(b)
			}
			e.noteDeleted(v)
			if v, err = settled(v); err != nil {
				return nil, err
			}
			cells[i] = v
		}
		res.Rows.Data = append(res.Rows.Data, cells)
	}
	if len(ret.order) > 0 {
		res.Rows.Ordered, res.Rows.Ties = true, out.ties
	}
	if q.Writes() {
		if res.Final, err = e.final(); err != nil {
			return nil, err
		}
	}
	if e.readDeleted {
		return nil, fmt.Errorf("%w: reads a deleted entity", ErrUnsupported)
	}
	if e.heldDelete {
		return nil, fmt.Errorf("%w: deletes a node before its last relationship", ErrUnsupported)
	}
	return res, nil
}

// unlessOpen returns err, or that the answer is open when the statement has read a
// deleted entity before: an engine may have dropped the row that fails.
func (e *scopeEval) unlessOpen(err error) error {
	if e.readDeleted && errors.Is(err, errScopeFails) {
		return fmt.Errorf("%w: reads a deleted entity, and fails", ErrUnsupported)
	}
	return err
}

// settled replaces the unordered lists inside a returned value. One of several
// elements has no single answer.
func settled(v any) (any, error) {
	switch v := v.(type) {
	case scopeBag:
		if len(v) > 1 {
			return nil, fmt.Errorf("%w: an unordered list inside a list", ErrUnsupported)
		}
		return settled([]any(v))
	case []any:
		out := make([]any, len(v))
		for i, el := range v {
			s, err := settled(el)
			if err != nil {
				return nil, err
			}
			out[i] = s
		}
		return out, nil
	}
	return v, nil
}

func projectedNames(p *cProj, q *ScopeQuery) []string {
	if !p.star {
		names := make([]string, len(p.items))
		for i, it := range p.items {
			names[i] = it.alias
		}
		return names
	}
	c := newScopeChecker()
	return slices.Sorted(maps.Keys(c.clauses(q.clauses, scopeVars{})))
}

func (e *scopeEval) clauses(cs []scopeClause, rows []row) ([]row, error) {
	e.depth++
	defer func() { e.depth-- }()
	for i := range cs {
		out, err := e.clause(cs[i], rows)
		if err != nil {
			rest := cs[i+1:]
			if e.depth == 1 {
				rest = slices.Concat(rest, e.tail)
			}
			if p, ok := cs[i].(*cProj); ok && p.ret {
				return nil, err // the body of a CALL: the clauses after it decide
			}
			return nil, e.reach(cs, i, rest, err)
		}
		rows = out
	}
	return rows, nil
}

func (e *scopeEval) clause(cl scopeClause, rows []row) ([]row, error) {
	if _, proj := cl.(*cProj); !proj { // project notes its own
		e.noteReads(cl, rows)
	}
	var out []row
	var err error
	switch cl := cl.(type) {
	case *cMatch:
		for _, r := range rows {
			n := len(out)
			err = e.match(r, cl.paths, cl.where, func(m row) error {
				out = append(out, maps.Clone(m))
				return nil
			})
			if err != nil {
				return nil, err
			}
			if cl.optional && len(out) == n {
				m := maps.Clone(r)
				for _, p := range cl.paths {
					for _, v := range pathNames(p) {
						if _, bound := m[v]; !bound {
							m[v] = nil
						}
					}
				}
				out = append(out, m)
			}
		}
	case *cUnwind:
		for _, r := range rows {
			v, err := e.eval(cl.x, r)
			if err != nil {
				return nil, err
			}
			for _, el := range elements(v) {
				m := maps.Clone(r)
				m[cl.v] = el
				out = append(out, m)
			}
		}
	case *cProj:
		p, perr := e.project(cl, rows)
		if perr != nil {
			return nil, perr
		}
		out = p.rows
		if e.keep != nil {
			for _, r := range out {
				for v, x := range e.keep {
					r[v] = x
				}
			}
		}
	case *cCall:
		writes := slices.ContainsFunc(cl.body, writesGraph)
		if writes {
			e.wrote, e.made, e.inCall = map[scopeCell]scopeWrite{}, false, true
		}
		parts := make([][]row, len(rows))
		for i := range rows {
			if writes {
				i = rowAt(i, len(rows), e.order)
				e.callRow = i
			}
			r := rows[i]
			in := row{}
			for _, v := range cl.imports {
				in[v] = r[v]
			}
			keep := e.keep
			e.keep = nil
			sub, err := e.clauses(cl.body, []row{in})
			e.keep = keep
			if err != nil {
				return nil, err
			}
			if isUpdate(cl.body[len(cl.body)-1]) {
				parts[i] = []row{r}
				continue
			}
			for _, s := range sub {
				m := maps.Clone(r)
				maps.Copy(m, s)
				parts[i] = append(parts[i], m)
			}
		}
		e.inCall, e.callRow = false, 0
		out = slices.Concat(parts...)
	default:
		if out, err = e.update(cl, rows); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// elements returns the elements of a list value; a null list has none.
func elements(v any) []any {
	switch v := v.(type) {
	case []any:
		return v
	case scopeBag:
		return v
	}
	return nil
}

func isEntity(v any) bool {
	switch v.(type) {
	case NodeRef, RelRef:
		return true
	}
	return false
}

// readOf matches the variable of a property or a label that an expression reads.
var readOf = regexp.MustCompile(`(\w+)(?:\.\w|:[A-Z])`)

// writeReads writes the parts of a clause that read: for a SET, a REMOVE or a DELETE
// that is not the entity it writes to.
func writeReads(b *scopeWriter, c scopeClause) {
	b.put(" ")
	switch c := c.(type) {
	case *cSet:
		c.x.write(b)
	case *cSetMap:
		for _, p := range c.props {
			p.x.write(b)
			b.put(" ")
		}
	case *cRemove, *cLabel, *cDelete:
	case *cMerge:
		c.path.write(b)
		for _, s := range slices.Concat(c.onCreate, c.onMatch) {
			writeReads(b, s)
		}
	case *cForeach:
		c.list.write(b)
		for _, u := range c.body {
			writeReads(b, u)
		}
	case *cCall:
		for _, u := range c.body {
			writeReads(b, u)
		}
	default:
		writeClauses(b, []scopeClause{c})
	}
}

// noteReads notes a clause that names a property or a label of a deleted entity, on
// any of rows. Whether an engine that need not reach the read fails is open; only a
// property that RETURN lists by itself is always read (see project).
func (e *scopeEval) noteReads(c scopeClause, rows []row) {
	if len(e.dead) == 0 {
		return
	}
	if p, ok := c.(*cProj); ok && p.ret && p.skip < 0 && p.limit < 0 {
		rest := *p
		rest.items = slices.DeleteFunc(slices.Clone(p.items), func(it scopeItem) bool { _, bare := it.x.(xProp); return bare })
		c = &rest
	}
	var b scopeWriter
	writeReads(&b, c)
	for _, m := range readOf.FindAllStringSubmatch(b.String(), -1) {
		for _, r := range rows {
			if v := r[m[1]]; isEntity(v) && e.dead[v] {
				e.readDeleted = true
				return
			}
		}
	}
}

// noteDeleted notes a value whose reading openCypher and docs/cypher.md leave open: a
// path with a deleted element. A deleted node or relationship keeps its identity and,
// the relationship, its type (TCK Return2 [14]; docs/cypher.md, DELETE).
func (e *scopeEval) noteDeleted(v any) {
	switch v := v.(type) {
	case PathRef:
		for _, id := range v.Nodes {
			e.readDeleted = e.readDeleted || e.dead[NodeRef{ID: id}]
		}
		for _, id := range v.Rels {
			e.readDeleted = e.readDeleted || e.dead[RelRef{ID: id}]
		}
	case []any:
		for _, x := range v {
			e.noteDeleted(x)
		}
	}
}

// propCheck is a condition on a complete assignment: the entity's properties
// satisfy its property map.
type propCheck struct {
	entity any
	props  []scopeProp
}

type scopeMatch struct {
	e      *scopeEval
	r      row
	paths  []*scopePath
	where  scopeExpr
	used   map[int]bool
	checks []propCheck
	emit   func(row) error
}

// match calls emit with every assignment of paths that extends r. The row is
// reused: emit clones it to keep it.
func (e *scopeEval) match(r row, paths []*scopePath, where scopeExpr, emit func(row) error) error {
	for _, p := range paths {
		for _, v := range pathNames(p) {
			e.noteDeleted(r[v])
			e.readDeleted = e.readDeleted || r[v] != nil && isEntity(r[v]) && e.dead[r[v]]
			if _, number := r[v].(int64); number {
				return fmt.Errorf("%w: %s", errNumberEntity, v)
			}
		}
	}
	m := &scopeMatch{e: e, r: maps.Clone(r), paths: paths, where: where, used: map[int]bool{}, emit: emit}
	return m.path(0)
}

func (m *scopeMatch) path(i int) error {
	if i == len(m.paths) {
		return m.complete()
	}
	p := m.paths[i]
	for n := range m.e.g.Nodes {
		if m.e.dead[NodeRef{ID: m.e.g.Nodes[n].ID}] {
			continue
		}
		err := m.node(p.nodes[0], n, func() error {
			ref := PathRef{Nodes: []uint64{m.e.g.Nodes[n].ID}}
			return m.hop(i, 0, n, ref)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *scopeMatch) complete() error {
	if err := m.e.step(); err != nil {
		return err
	}
	for _, c := range m.checks {
		ok, err := m.e.holds(c, m.r)
		if err != nil || !ok {
			return err
		}
	}
	if m.where != nil {
		v, err := m.e.eval(m.where, m.r)
		if err != nil || v != true {
			return err
		}
	}
	return m.emit(m.r)
}

func (e *scopeEval) holds(c propCheck, r row) (bool, error) {
	for _, p := range c.props {
		want, err := e.eval(p.x, r)
		if err != nil {
			return false, err
		}
		eq, err := equal(e.prop(c.entity, p.key), want)
		if err != nil || eq != triTrue {
			return false, err
		}
	}
	return true, nil
}

// element binds v to entity, adds its property map to the conditions and calls
// next, unless v is bound to another value.
func (m *scopeMatch) element(v string, entity any, props []scopeProp, next func() error) error {
	if v != "" {
		have, bound := m.r[v]
		if bound && have != entity {
			return nil
		}
		if !bound {
			m.r[v] = entity
			defer delete(m.r, v)
		}
	}
	if len(props) > 0 {
		c := propCheck{entity: entity, props: props}
		// A map of literals prunes at once; the answer is the same.
		if !slices.ContainsFunc(props, func(p scopeProp) bool { _, lit := p.x.(xInt); return !lit }) {
			if ok, err := m.e.holds(c, m.r); err != nil || !ok {
				return err
			}
		} else {
			m.checks = append(m.checks, c)
			defer func() { m.checks = m.checks[:len(m.checks)-1] }()
		}
	}
	return next()
}

// hasLabel reports whether labels, joined by colons, hold label.
func hasLabel(labels, label string) bool { return slices.Contains(strings.Split(labels, ":"), label) }

func (m *scopeMatch) node(n *scopeNode, at int, next func() error) error {
	g := &m.e.g.Nodes[at]
	if n.label != "" && !hasLabel(g.Label, n.label) {
		return nil
	}
	return m.element(n.v, NodeRef{ID: g.ID}, n.props, next)
}

// hop matches relationship pattern j of path i from node at.
func (m *scopeMatch) hop(i, j, at int, ref PathRef) error {
	p := m.paths[i]
	if j == len(p.rels) {
		if p.v == "" {
			return m.path(i + 1)
		}
		m.r[p.v] = PathRef{Nodes: slices.Clone(ref.Nodes), Rels: slices.Clone(ref.Rels)}
		defer delete(m.r, p.v)
		return m.path(i + 1)
	}
	rp := p.rels[j]
	arrive := func(to int, ref PathRef) error {
		return m.node(p.nodes[j+1], to, func() error { return m.hop(i, j+1, to, ref) })
	}
	extend := func(ref PathRef, k, to int) PathRef {
		return PathRef{
			Nodes: append(slices.Clone(ref.Nodes), m.e.g.Nodes[to].ID),
			Rels:  append(slices.Clone(ref.Rels), m.e.g.Rels[k].ID),
		}
	}
	if !rp.varlen {
		return m.traverse(rp, at, func(k, to int) error {
			return m.element(rp.v, RelRef{ID: m.e.g.Rels[k].ID}, rp.props, func() error {
				return arrive(to, extend(ref, k, to))
			})
		})
	}
	bound, isBound := m.r[rp.v]
	if isBound && bound == nil {
		return nil
	}
	lo, hi := rp.lo, rp.hi
	list := elements(bound)
	if isBound {
		// The hops are the relationships of the list, in order (TCK Match4 [8],
		// Match9 [6] and [7]).
		if len(list) == 0 || slices.Contains(list, nil) {
			return fmt.Errorf("%w: a bound list that is empty or holds null", ErrUnsupported)
		}
		lo, hi = len(list), len(list)
	}
	var walk func(at, depth int, ref PathRef, trail []any) error
	walk = func(at, depth int, ref PathRef, trail []any) error {
		if depth >= lo {
			if rp.v != "" && !isBound {
				m.r[rp.v] = slices.Clone(trail)
			}
			err := arrive(at, ref)
			if rp.v != "" && !isBound {
				delete(m.r, rp.v)
			}
			if err != nil {
				return err
			}
		}
		if depth == hi {
			return nil
		}
		return m.traverse(rp, at, func(k, to int) error {
			rel := RelRef{ID: m.e.g.Rels[k].ID}
			if isBound && list[depth] != rel {
				return nil
			}
			return m.element("", rel, rp.props, func() error {
				return walk(to, depth+1, extend(ref, k, to), append(slices.Clone(trail), rel))
			})
		})
	}
	return walk(at, 0, ref, []any{})
}

// traverse calls f with every unused relationship that leaves node at as rp's
// direction and type admit, and the node at its other end. An undirected pattern
// takes a self-loop once (TCK Match7 [24]).
func (m *scopeMatch) traverse(rp *scopeRel, at int, f func(k, to int) error) error {
	for k := range m.e.g.Rels {
		rel := &m.e.g.Rels[k]
		if m.used[k] || m.e.dead[RelRef{ID: rel.ID}] || rp.typ != "" && rp.typ != rel.Type {
			continue
		}
		to := -1
		switch {
		case rel.Src == at && rp.dir >= 0:
			to = rel.Dst
		case rel.Dst == at && rp.dir <= 0:
			to = rel.Src
		}
		if to < 0 {
			continue
		}
		if err := m.e.step(); err != nil {
			return err
		}
		m.used[k] = true
		err := f(k, to)
		m.used[k] = false
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *scopeEval) prop(entity any, key string) any { return e.propsOf(entity)[key] }

func (e *scopeEval) eval(x scopeExpr, r row) (any, error) {
	if _, prop := x.(xProp); refuses(x) && !prop {
		e.reached[exprText(x)] = true
	}
	switch x := x.(type) {
	case xInt:
		return int64(x), nil
	case xNull:
		return nil, nil
	case xVar:
		v, ok := r[string(x)]
		if !ok {
			return nil, fmt.Errorf("%w: undefined %s", ErrUnsupported, string(x))
		}
		return v, nil
	case xLit:
		return x.v, nil
	case *xNeg:
		v, err := e.eval(x.x, r)
		if err != nil || v == nil {
			return nil, err
		}
		if !isNumber(v) {
			return nil, typed("-(%s)", Render(v))
		}
		return numeric("*", v, int64(-1))
	case xProp:
		v, err := e.eval(xVar(x.v), r)
		if err != nil || v == nil {
			return nil, err
		}
		if !isEntity(v) {
			e.reached[exprText(x)] = true
			return property(v, x.key)
		}
		return e.prop(v, x.key), nil
	case xLabel:
		v, err := e.eval(xVar(x.v), r)
		if err != nil || v == nil {
			return nil, err
		}
		n, _ := v.(NodeRef)
		e.readDeleted = e.readDeleted || e.dead[n]
		return hasLabel(e.g.Nodes[e.byID[n.ID]].Label, x.label), nil
	case *xBin:
		return e.binary(x, r)
	case *xNot:
		v, err := e.eval(x.x, r)
		if err != nil {
			return nil, err
		}
		t, _ := logical(v)
		return triNot(t).value(), nil
	case *xIsNull:
		v, err := e.eval(x.x, r)
		return (v == nil) != x.not, err
	case *xFn:
		return e.function(x, r)
	case xList:
		out := make([]any, len(x))
		for i, el := range x {
			v, err := e.eval(el, r)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	case *xComp:
		src, err := e.eval(x.src, r)
		if err != nil || src == nil {
			return nil, err
		}
		out := []any{}
		for _, el := range elements(src) {
			inner := maps.Clone(r)
			inner[x.v] = el
			if err := e.appendIf(&out, x.where, x.out, inner); err != nil {
				return nil, err
			}
		}
		if _, bag := src.(scopeBag); bag {
			return scopeBag(out), nil
		}
		return out, nil
	case *xQuant:
		v, err := e.quantifier(x, r)
		return v, openIfTyped(err)
	case *xPatComp:
		out := []any{}
		err := e.match(r, []*scopePath{x.path}, nil, func(m row) error { return e.appendIf(&out, x.where, x.out, m) })
		return scopeBag(out), err
	case *xPattern:
		n := 0
		err := e.match(r, []*scopePath{x.path}, nil, func(row) error { n++; return nil })
		return n > 0, err
	case *xSub:
		keep := e.keep
		e.keep = r
		rows, err := e.clauses(x.body, []row{maps.Clone(r)})
		e.keep = keep
		if x.kind == "EXISTS" {
			return len(rows) > 0, openIfTyped(err) // the first row settles it
		}
		return int64(len(rows)), err
	}
	return nil, fmt.Errorf("%w: expression %T", ErrUnsupported, x)
}

// quantifier evaluates any, all, none and single (openCypher 9, "Predicate
// functions"; TCK Quantifier1 to 12 give the answers on null).
func (e *scopeEval) quantifier(x *xQuant, r row) (any, error) {
	src, err := e.eval(x.src, r)
	if err != nil || src == nil {
		return nil, err
	}
	yes, no, unknown := 0, 0, 0
	for _, el := range elements(src) {
		inner := maps.Clone(r)
		inner[x.v] = el
		v, err := e.eval(x.where, inner)
		if err != nil {
			return nil, err
		}
		switch v {
		case true:
			yes++
		case false:
			no++
		default:
			unknown++
		}
	}
	switch {
	case x.kind == "any" && yes > 0, x.kind == "all" && no+unknown == 0, x.kind == "none" && yes+unknown == 0, x.kind == "single" && yes == 1 && unknown == 0:
		return true, nil
	case x.kind == "any" && unknown == 0, x.kind == "all" && no > 0, x.kind == "none" && yes > 0, x.kind == "single" && (yes > 1 || unknown == 0):
		return false, nil
	}
	return nil, nil
}

func (e *scopeEval) appendIf(out *[]any, where, x scopeExpr, r row) error {
	if where != nil {
		v, err := e.eval(where, r)
		if err != nil || v != true {
			return err
		}
	}
	v, err := e.eval(x, r)
	*out = append(*out, v)
	return err
}

func (e *scopeEval) binary(x *xBin, r row) (any, error) {
	a, err := e.eval(x.l, r)
	b, errRight := e.eval(x.r, r)
	if x.op == "AND" || x.op == "OR" {
		decides := x.op == "OR" // the operand that settles the answer alone
		if errors.Is(err, errScopeFails) && b == decides || errors.Is(errRight, errScopeFails) && a == decides {
			return nil, fmt.Errorf("%w: a type error that need not be reached", ErrUnsupported)
		}
		// An operand without an answer, as the id of a created node, may be the one that decides.
		for _, open := range []error{err, errRight} {
			if errors.Is(open, ErrUnsupported) {
				return nil, open
			}
		}
	}
	if err := cmp.Or(err, errRight); err != nil {
		return nil, err
	}
	switch x.op {
	case "AND", "OR":
		l, _ := logical(a)
		r, _ := logical(b)
		if x.op == "AND" {
			return triAnd(l, r).value(), nil
		}
		return triOr(l, r).value(), nil
	case "+", "-", "*", "/", "%", "^":
		return arithmetic(x.op, a, b)
	case "=~":
		return matches(a, b)
	case "IN":
		if b == nil {
			return nil, nil
		}
		return in(a, elements(b))
	}
	if a, err = settled(a); err != nil {
		return nil, err
	}
	if b, err = settled(b); err != nil {
		return nil, err
	}
	return compareOp(x.op, a, b)
}

func (e *scopeEval) function(x *xFn, r row) (any, error) {
	args := make([]any, len(x.args))
	for i, a := range x.args {
		v, err := e.eval(a, r)
		if err != nil && x.name == "coalesce" {
			return nil, openIfTyped(err)
		}
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	if _, ok := temporals[x.name]; ok {
		return temporal(x.name, args[0])
	}
	if x.name == "coalesce" {
		if args[0] != nil {
			return args[0], nil
		}
		return args[1], nil
	}
	if args[0] == nil {
		return nil, nil
	}
	if x.name == "size" {
		return int64(len(elements(args[0]))), nil
	}
	e.noteDeleted(args[0])
	if n, ok := args[0].(NodeRef); ok && n.ID >= createdBase {
		return nil, fmt.Errorf("%w: the identity of a created node", ErrUnsupported)
	}
	if r, ok := args[0].(RelRef); ok && r.ID >= createdBase && x.name == "id" {
		return nil, fmt.Errorf("%w: the identity of a created relationship", ErrUnsupported)
	}
	switch v := args[0].(type) {
	case NodeRef:
		return int64(v.ID), nil //nolint:gosec // G115: identities of a small graph
	case RelRef:
		if x.name == "type" {
			return e.g.Rels[e.relID[v.ID]].Type, nil
		}
		return int64(v.ID), nil //nolint:gosec // G115: identities of a small graph
	case PathRef:
		var out []any
		switch x.name {
		case "length":
			return int64(len(v.Rels)), nil
		case "nodes":
			for _, id := range v.Nodes {
				out = append(out, NodeRef{ID: id})
			}
		case "relationships":
			out = []any{}
			for _, id := range v.Rels {
				out = append(out, RelRef{ID: id})
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnsupported, x.name)
}

type scopeProjected struct {
	rows []row
	ties []int
}

// hasBag reports a list of undefined order, which has no equality.
func hasBag(r row) bool {
	for _, v := range r {
		if b, ok := v.(scopeBag); ok && len(b) > 1 {
			return true
		}
	}
	return false
}

func rowKey(r row) string {
	k := ""
	for _, name := range slices.Sorted(maps.Keys(r)) {
		k += name + "=" + equivKey(r[name]) + "\x00"
	}
	return k
}

func (e *scopeEval) project(p *cProj, in []row) (scopeProjected, error) {
	e.noteReads(p, in)
	cells := make([]row, 0, len(in)) // the projected variables
	sees := make([]row, 0, len(in))  // what ORDER BY and WHERE read
	if slices.ContainsFunc(p.items, func(it scopeItem) bool { _, agg := it.x.(*xAgg); return agg }) {
		groups, err := e.group(p, in)
		if err != nil && p.limit == 0 {
			return scopeProjected{}, openIfTyped(err) // no group is asked for
		}
		if err != nil {
			return scopeProjected{}, err
		}
		cells, sees = groups, groups
	} else {
		for _, r := range in {
			c := row{}
			if p.star {
				c = maps.Clone(r)
			}
			for _, it := range p.items {
				open := e.readDeleted
				v, err := e.eval(it.x, r)
				if err != nil {
					return scopeProjected{}, p.valueErr(err, it.alias, p.sorts())
				}
				// TCK Return2 [15], [17]. Inside an expression, or under a LIMIT, an
				// engine need not reach the property.
				if x, bare := it.x.(xProp); bare && p.ret && p.skip < 0 && p.limit < 0 && !open && isEntity(r[x.v]) && e.dead[r[x.v]] {
					e.readDeleted = false
					return scopeProjected{}, fmt.Errorf("%w: a property of a deleted entity", errScopeFails)
				}
				c[it.alias] = v
			}
			s := maps.Clone(r)
			maps.Copy(s, c)
			cells, sees = append(cells, c), append(sees, s)
		}
	}
	if p.distinct {
		seen := map[string]bool{}
		var kept []row
		for _, c := range cells {
			if hasBag(c) {
				return scopeProjected{}, fmt.Errorf("%w: DISTINCT over an unordered list", ErrUnsupported)
			}
			if k := rowKey(c); !seen[k] {
				seen[k] = true
				kept = append(kept, c)
			}
		}
		cells, sees = kept, kept
	}
	ties := make([]int, len(cells))
	if len(p.order) > 0 {
		var err error
		if cells, sees, ties, err = e.sort(p, cells, sees); err != nil {
			return scopeProjected{}, err
		}
	}
	if p.where == nil {
		return scopeProjected{rows: cells, ties: ties}, nil
	}
	var out scopeProjected
	for i, s := range sees {
		v, err := e.eval(p.where, s)
		if err != nil {
			return scopeProjected{}, err
		}
		if v == true {
			out.rows, out.ties = append(out.rows, cells[i]), append(out.ties, ties[i])
		}
	}
	return out, nil
}

// sort orders the rows and applies SKIP and LIMIT. A cut between rows that tie
// and differ is ErrUnsupported.
func (e *scopeEval) sort(p *cProj, cells, sees []row) (outCells, outSees []row, outTies []int, err error) {
	keys := make([][]any, len(cells))
	for i, s := range sees {
		for _, o := range p.order {
			v, err := e.eval(o.x, s)
			if err != nil {
				return nil, nil, nil, held(err, "", true)
			}
			if !sortable(v) {
				return nil, nil, nil, errOpenValue
			}
			keys[i] = append(keys[i], v)
		}
	}
	compare := func(a, b int) int {
		for j, o := range p.order {
			c := order(keys[a][j], keys[b][j])
			if o.desc {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return 0
	}
	perm := make([]int, len(cells))
	for i := range perm {
		perm[i] = i
	}
	slices.SortStableFunc(perm, compare)
	from, to := min(max(p.skip, 0), len(perm)), len(perm)
	if p.limit >= 0 {
		to = min(to, from+p.limit)
	}
	for _, cut := range []int{from, to} {
		if cut == 0 || cut == len(perm) || compare(perm[cut-1], perm[cut]) != 0 {
			continue
		}
		for i := range perm {
			if compare(perm[i], perm[cut]) == 0 && (hasBag(sees[perm[i]]) || rowKey(sees[perm[i]]) != rowKey(sees[perm[cut]])) {
				return nil, nil, nil, fmt.Errorf("%w: SKIP or LIMIT cuts a tie", ErrUnsupported)
			}
		}
	}
	tie := 0
	for i := from; i < to; i++ {
		if i > from && compare(perm[i-1], perm[i]) != 0 {
			tie++
		}
		outCells, outSees, outTies = append(outCells, cells[perm[i]]), append(outSees, sees[perm[i]]), append(outTies, tie)
	}
	return outCells, outSees, outTies, nil
}

// group evaluates an aggregating projection: one row per distinct tuple of the
// items that do not aggregate, or one row when all of them do.
func (e *scopeEval) group(p *cProj, in []row) ([]row, error) {
	if p.star {
		return nil, fmt.Errorf("%w: * beside an aggregate", ErrUnsupported)
	}
	members := map[string][]row{}
	keys := map[string]row{}
	var order []string
	plain := 0
	for _, it := range p.items {
		if _, agg := it.x.(*xAgg); !agg {
			plain++
		}
	}
	if plain == 0 {
		order, keys[""] = []string{""}, row{}
	}
	for _, r := range in {
		key := row{}
		for _, it := range p.items {
			if _, agg := it.x.(*xAgg); agg {
				continue
			}
			v, err := e.eval(it.x, r)
			if err != nil {
				return nil, held(err, "", true) // it makes the groups
			}
			key[it.alias] = v
		}
		if hasBag(key) {
			return nil, fmt.Errorf("%w: grouping by an unordered list", ErrUnsupported)
		}
		k := rowKey(key)
		if _, ok := keys[k]; !ok {
			keys[k] = key
			order = append(order, k)
		}
		members[k] = append(members[k], r)
	}
	out := make([]row, 0, len(order))
	for _, k := range order {
		for _, it := range p.items {
			a, agg := it.x.(*xAgg)
			if !agg {
				continue
			}
			item := &aggItem{name: a.name, distinct: a.distinct, star: a.arg == nil}
			var vals []any
			for _, r := range members[k] {
				if a.arg == nil {
					break
				}
				v, err := e.eval(a.arg, r)
				if err != nil {
					return nil, p.valueErr(err, it.alias, true)
				}
				if b, ok := v.(scopeBag); ok && a.distinct && len(b) > 1 {
					return nil, fmt.Errorf("%w: DISTINCT over an unordered list", ErrUnsupported)
				}
				vals = append(vals, v)
			}
			var v any
			var err error
			if typedAggregates[a.name] && a.arg != nil {
				if len(vals) > 0 {
					e.reached[exprText(a)] = true
				}
				v, err = aggregateTyped(a.name, a.distinct, vals)
			} else {
				v, err = aggResult(item, vals, int64(len(members[k])))
			}
			if err != nil {
				return nil, p.valueErr(err, it.alias, true)
			}
			if a.name == "collect" {
				v = scopeBag(elements(v))
			}
			keys[k][it.alias] = v
		}
		out = append(out, keys[k])
	}
	return out, nil
}
