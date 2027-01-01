package cyphergen

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
)

// scope_write.go — the updating clauses of the scope profile, UNION, and the graph
// a statement leaves (rmp #3856).
//
// A clause sees the graph as the clauses before it left it (TCK Create3 [3]). A
// MERGE sees what its earlier rows created. A statement whose answer or graph
// changes when every updating clause takes its rows in another order has no single
// answer, and is left out; four orders are tried.

type (
	cCreate struct{ paths []*scopePath }
	// cMerge is MERGE path, with ON CREATE SET and ON MATCH SET of a property, a map
	// or a label.
	cMerge struct {
		path              *scopePath
		onCreate, onMatch []scopeClause // SET clauses
	}
	cRemove struct{ v, key string }
	// cSetMap is SET v = map, or SET v += map with add; from, when set, is the
	// entity whose properties stand for the map.
	cSetMap struct {
		v, from string
		add     bool
		props   []scopeProp
	}
	// cLabel is SET v:label, or REMOVE v:label.
	cLabel struct {
		v, label string
		remove   bool
	}
	cDelete struct {
		v      string
		detach bool
	}
)

func (c *cCreate) write(b *scopeWriter) {
	b.put("CREATE ")
	for i, p := range c.paths {
		if i > 0 {
			b.put(", ")
		}
		p.write(b)
	}
}

func (c *cSetMap) write(b *scopeWriter) {
	b.put("SET " + c.v + map[bool]string{false: " =", true: " +="}[c.add])
	switch {
	case c.from != "":
		b.put(" " + c.from)
	case len(c.props) == 0:
		b.put(" {}")
	default:
		writeProps(b, c.props)
	}
}

func (c *cLabel) write(b *scopeWriter) {
	b.put(map[bool]string{false: "SET ", true: "REMOVE "}[c.remove] + c.v + ":" + c.label)
}

func (c *cMerge) write(b *scopeWriter) {
	b.put("MERGE ")
	c.path.write(b)
	for _, a := range []struct {
		on   string
		sets []scopeClause
	}{{" ON CREATE ", c.onCreate}, {" ON MATCH ", c.onMatch}} {
		for _, s := range a.sets {
			b.put(a.on)
			s.write(b)
		}
	}
}

func (c *cRemove) write(b *scopeWriter) { b.put("REMOVE " + c.v + "." + c.key) }

func (c *cDelete) write(b *scopeWriter) {
	if c.detach {
		b.put("DETACH ")
	}
	b.put("DELETE " + c.v)
}

// Union returns q UNION other, or q UNION ALL other.
func (q *ScopeQuery) Union(other *ScopeQuery, all bool) *ScopeQuery {
	return &ScopeQuery{clauses: q.clauses, union: append(slices.Clone(q.union), other.clauses), all: all}
}

func (q *ScopeQuery) branches() [][]scopeClause {
	return append([][]scopeClause{q.clauses}, q.union...)
}

// checkUnion checks the branches of a UNION: reads that return the same columns. The
// ORDER BY and LIMIT of a branch are its own; the union has no order.
func (c *scopeChecker) checkUnion(q *ScopeQuery) {
	var cols []string
	for i, cs := range q.branches() {
		p, ok := cs[len(cs)-1].(*cProj)
		if !ok || !p.ret || p.star || slices.ContainsFunc(cs, writesGraph) {
			c.bad()
			return
		}
		names := make([]string, len(p.items))
		for j, it := range p.items {
			names[j] = it.alias
		}
		if i > 0 {
			if !slices.Equal(names, cols) {
				c.bad()
			}
			c.ever = scopeVars{}
			c.clauses(cs, scopeVars{})
		}
		cols = names
	}
	c.tag("union")
	for _, cs := range q.branches() {
		if p, _ := cs[len(cs)-1].(*cProj); len(p.order) > 0 {
			c.tag("union-order-by")
		}
	}
	if q.all {
		c.tag("union-all")
	}
}

// updating checks one updating clause and returns the variables it leaves.
func (c *scopeChecker) updating(cl scopeClause, vars scopeVars) scopeVars {
	switch cl := cl.(type) {
	case *cCreate:
		c.tag("create")
		if len(cl.paths) == 0 {
			c.bad()
		}
		if len(cl.paths) > 1 {
			c.tag("create-paths")
		}
		for _, p := range cl.paths {
			vars = c.creates(p, vars, false)
		}
	case *cSetMap:
		if cl.add {
			c.tag("set-add-map")
		} else {
			c.tag("set-map")
		}
		if t := c.expr(xVar(cl.v), vars); t != tyNode && t != tyRel {
			c.bad()
		}
		if cl.from != "" {
			c.tag("set-from-entity")
			if t := c.expr(xVar(cl.from), vars); t != tyNode && t != tyRel || len(cl.props) > 0 {
				c.bad()
			}
		}
		keys := map[string]bool{}
		for _, pr := range cl.props {
			_, null := pr.x.(xNull)
			if keys[pr.key] || !null && c.expr(pr.x, vars) != tyInt || strings.Contains(exprText(pr.x), ".") {
				c.bad()
			}
			keys[pr.key] = true
		}
	case *cLabel:
		if cl.remove {
			c.tag("remove-label")
		} else {
			c.tag("set-label")
		}
		if c.expr(xVar(cl.v), vars) != tyNode {
			c.bad()
		}
	case *cMerge:
		c.tag("merge")
		vars = c.creates(cl.path, vars, true)
		if len(cl.onCreate)+len(cl.onMatch) > 0 {
			c.tag("merge-on")
		}
		for _, s := range slices.Concat(cl.onCreate, cl.onMatch) {
			switch s := s.(type) {
			case *cSet:
			case *cSetMap:
				c.tag("merge-on-map")
				if vars[s.v] == tyNode && vars[s.from] == tyRel {
					c.tag("merge-node-copies-relationship")
				}
				if vars[s.v] == tyRel && slices.ContainsFunc(s.props, func(p scopeProp) bool { _, null := p.x.(xNull); return null }) {
					c.tag("merge-relationship-map-null")
				}
			case *cLabel:
				if s.remove {
					c.bad()
				}
			default:
				c.bad()
			}
			c.updating(s, vars)
		}
	case *cSet:
		c.tag("set")
		c.set(cl, vars)
	case *cRemove:
		c.tag("remove")
		if t := c.expr(xVar(cl.v), vars); t != tyNode && t != tyRel {
			c.bad()
		}
	case *cDelete:
		c.tag("delete")
		t := c.expr(xVar(cl.v), vars)
		if t != tyNode && (t != tyRel || cl.detach) {
			c.bad()
		}
		c.gone[cl.v] = true
	}
	return vars
}

// creates checks the path of CREATE or MERGE and returns vars with the variables it
// binds.
func (c *scopeChecker) creates(p *scopePath, vars scopeVars, merge bool) scopeVars {
	p.writes, p.bound = true, map[string]bool{}
	for v, t := range vars {
		p.bound[v] = t == tyNode
	}
	vars = maps.Clone(vars)
	bind := func(v string, t scopeType, bare bool) {
		have, ok := vars[v]
		switch {
		case v == "":
		case !ok:
			vars[v] = t
		case have == tyInt && t == tyNode:
			c.tag("number-as-entity")
		case have != t || !bare || t == tyRel:
			c.bad()
		default:
			c.tag("writes-onto-bound-node")
		}
	}
	value := func(ps []scopeProp) {
		for _, pr := range ps {
			switch x := pr.x.(type) {
			case xInt:
			case xVar:
				if c.expr(x, vars) != tyInt {
					c.bad()
				}
			default:
				c.bad()
			}
		}
	}
	if n := p.nodes[0]; len(p.nodes) == 1 && vars[n.v] != tyAny {
		c.bad()
	}
	if merge && len(p.rels) > 1 {
		c.bad()
	}
	for _, n := range p.nodes {
		bind(n.v, tyNode, n.label == "" && len(n.props) == 0)
		value(n.props)
	}
	for _, r := range p.rels {
		if r.typ == "" || r.varlen || r.dir == 0 && !merge {
			c.bad()
		}
		if r.dir == 0 {
			c.tag("merge-undirected")
		}
		bind(r.v, tyRel, false)
		value(r.props)
	}
	if p.v != "" {
		if _, had := vars[p.v]; had {
			c.bad()
		}
		vars[p.v] = tyPath
	}
	return vars
}

// ─── evaluation ─────────────────────────────────────────────────────────────

// errScopeFails marks a statement that must fail.
var errScopeFails = errors.New("cyphergen: the statement must fail")

// createdBase numbers the entities the evaluator creates.
const createdBase = 1 << 40

// writable gives the evaluator a graph of its own.
func (e *scopeEval) writable() {
	g := &ScopeGraph{Nodes: slices.Clone(e.g.Nodes), Rels: slices.Clone(e.g.Rels)}
	for i := range g.Nodes {
		g.Nodes[i].Props = maps.Clone(g.Nodes[i].Props)
	}
	for i := range g.Rels {
		g.Rels[i].Props = maps.Clone(g.Rels[i].Props)
	}
	e.g = g
}

// final returns the graph without the deleted entities.
func (e *scopeEval) final() (*ScopeGraph, error) {
	out := &ScopeGraph{}
	at := map[int]int{}
	for i, n := range e.g.Nodes {
		if !e.dead[NodeRef{ID: n.ID}] {
			at[i] = len(out.Nodes)
			out.Nodes = append(out.Nodes, n)
		}
	}
	for _, r := range e.g.Rels {
		if e.dead[RelRef{ID: r.ID}] {
			continue
		}
		src, ok := at[r.Src]
		dst, ok2 := at[r.Dst]
		if !ok || !ok2 {
			return nil, fmt.Errorf("%w: a deleted node keeps a relationship", errScopeFails)
		}
		r.Src, r.Dst = src, dst
		out.Rels = append(out.Rels, r)
	}
	return out, nil
}

// rowOrders is the number of orders in which the evaluator tries the rows of the
// updating clauses.
const rowOrders = 4

// rowAt returns the row that comes i-th of n: as given, reversed, rotated by half,
// or the odd ones first.
func rowAt(i, n, order int) int {
	if order >= rowOrders { // one of many: a step that is prime to n visits every row
		step := 2*order + 1
		for gcd(step, n) != 1 {
			step++
		}
		return (i*step + order) % n
	}
	switch order {
	case 1:
		return n - 1 - i
	case 2:
		return (i + n/2) % n
	case 3:
		if i < n/2 {
			return 2*i + 1
		}
		return 2 * (i - n/2)
	}
	return i
}

// update runs one updating clause over rows, in the order the evaluator tries.
func (e *scopeEval) update(cl scopeClause, rows []row) ([]row, error) {
	out := make([][]row, len(rows))
	if !e.inCall {
		e.wrote, e.made = map[scopeCell]scopeWrite{}, false
	}
	for i := range rows {
		i = rowAt(i, len(rows), e.order)
		e.row = e.callRow<<16 + i
		var err error
		if out[i], err = e.updateRow(cl, rows[i]); err != nil {
			return nil, err
		}
	}
	e.noteHeld(cl)
	return slices.Concat(out...), nil
}

// noteHeld looks for a deleted node that keeps a relationship at the end of the clause cl.
func (e *scopeEval) noteHeld(cl scopeClause) {
	if _, ok := cl.(*cDelete); !ok || e.heldDelete {
		return
	}
	for _, r := range e.g.Rels {
		if !e.dead[RelRef{ID: r.ID}] && (e.dead[NodeRef{ID: e.g.Nodes[r.Src].ID}] || e.dead[NodeRef{ID: e.g.Nodes[r.Dst].ID}]) {
			e.heldDelete = true
			return
		}
	}
}

func (e *scopeEval) updateRow(cl scopeClause, r row) ([]row, error) {
	same := []row{r}
	switch cl := cl.(type) {
	case *cCreate:
		m := maps.Clone(r)
		for _, p := range cl.paths {
			if err := e.create(p, m); err != nil {
				return nil, err
			}
		}
		return []row{m}, nil
	case *cSetMap:
		return same, e.setMap(cl, r)
	case *cLabel:
		n, ok := r[cl.v].(NodeRef)
		if !ok {
			return same, nil
		}
		if e.dead[n] {
			return same, nil
		}
		node := &e.g.Nodes[e.byID[n.ID]]
		labels := slices.DeleteFunc(strings.Split(node.Label, ":"), func(l string) bool { return l == cl.label || l == "" })
		if !cl.remove {
			labels = append(labels, cl.label)
			slices.Sort(labels)
		}
		node.Label = strings.Join(labels, ":")
		return same, nil
	case *cMerge:
		return e.merge(cl, r)
	case *cSet:
		return same, e.set(cl, r)
	case *cRemove:
		if v := r[cl.v]; isEntity(v) && e.dead[v] {
			return same, nil
		}
		if props := e.propsOf(r[cl.v]); props != nil {
			delete(props, cl.key)
		}
		return same, nil
	case *cDelete:
		switch ref := r[cl.v].(type) {
		case NodeRef:
			e.dead[ref] = true
			for _, rel := range e.g.Rels {
				if at := e.byID[ref.ID]; cl.detach && (rel.Src == at || rel.Dst == at) {
					e.dead[RelRef{ID: rel.ID}] = true
				}
			}
		case RelRef:
			e.dead[ref] = true
		}
		return same, nil
	case *cForeach:
		v, err := e.eval(cl.list, r)
		if err != nil {
			return nil, err
		}
		if b, ok := v.(scopeBag); ok && len(b) > 1 {
			return nil, ErrOrderDependent
		}
		for _, el := range elements(v) {
			inner := maps.Clone(r)
			inner[cl.v] = el
			rows := []row{inner}
			for _, u := range cl.body {
				var next []row
				for _, in := range rows {
					out, err := e.updateRow(u, in)
					if err != nil {
						return nil, err
					}
					next = append(next, out...)
				}
				e.noteHeld(u)
				rows = next
			}
		}
		return same, nil
	}
	return nil, fmt.Errorf("%w: clause %T", ErrUnsupported, cl)
}

// scopeCell is one property of one entity, and scopeWrite the row that set it.
type (
	scopeCell struct {
		entity any
		key    string
	}
	scopeWrite struct {
		before any  // what the rows before row left, when shared
		shared bool // a row before row set the cell too
		row    int
		v      any
	}
)

func (e *scopeEval) set(s *cSet, r row) error {
	if v := r[s.v]; isEntity(v) && e.dead[v] {
		return nil // a write to a deleted entity does nothing (rmp #3913)
	}
	props := e.propsOf(r[s.v])
	if props == nil {
		return nil // SET on null has no effect
	}
	v, err := e.eval(s.x, r)
	if err != nil {
		return err
	}
	if err := e.noteWrite(r[s.v], s.key, v); err != nil {
		return err
	}
	if v == nil {
		delete(props, s.key) // TCK Set2 [1]
		return nil
	}
	props[s.key] = v
	return nil
}

// noteWrite refuses two rows that give one property different values: the last row
// wins, and openCypher does not order the rows.
func (e *scopeEval) noteWrite(entity any, key string, v any) error {
	cell := scopeCell{entity: entity, key: key}
	now := scopeWrite{row: e.row, v: v}
	if w, ok := e.wrote[cell]; ok {
		// The row may set the cell more than once, when two variables of it are one entity.
		if now.before, now.shared = w.before, w.shared; w.row != e.row {
			now.before, now.shared = w.v, true
		}
		if now.shared && now.before != v {
			return ErrOrderDependent
		}
	}
	e.wrote[cell] = now
	return nil
}

// setMap replaces the properties of an entity, or adds to them; a null value
// removes the property (TCK Set4, Set5).
func (e *scopeEval) setMap(s *cSetMap, r row) error {
	to, from := r[s.v], r[s.from]
	gone := isEntity(to) && e.dead[to]
	if s.from != "" && isEntity(from) && e.dead[from] {
		if gone || to == nil {
			e.readDeleted = true // whether the copy is reached is open
			return nil
		}
		return fmt.Errorf("%w: a copy of a deleted entity", errScopeFails) // rmp #3913
	}
	if gone {
		return nil
	}
	props := e.propsOf(r[s.v])
	if props == nil {
		return nil
	}
	values := map[string]any{}
	if s.from != "" {
		if r[s.from] == nil {
			return fmt.Errorf("%w: SET from null", ErrUnsupported)
		}
		for cell, w := range e.wrote {
			if cell.entity == r[s.from] && w.row != e.row {
				return ErrOrderDependent
			}
		}
		values = maps.Clone(e.propsOf(r[s.from]))
	}
	for _, p := range s.props {
		v, err := e.eval(p.x, r)
		if err != nil {
			return err
		}
		values[p.key] = v
	}
	if !s.add {
		for k := range props {
			if _, ok := values[k]; !ok {
				values[k] = nil
			}
		}
	}
	for _, k := range []string{"i", "j", "k", "w"} {
		v, ok := values[k]
		if !ok && s.add {
			continue
		}
		if err := e.noteWrite(r[s.v], k, v); err != nil {
			return err
		}
		if v == nil {
			delete(props, k)
		} else {
			props[k] = v
		}
	}
	return nil
}

// propsOf returns the live property map of an entity, nil for null, and notes the
// read of a deleted one.
func (e *scopeEval) propsOf(entity any) map[string]any {
	if e.dead[entity] {
		e.readDeleted = true
	}
	switch x := entity.(type) {
	case NodeRef:
		return e.g.Nodes[e.byID[x.ID]].Props
	case RelRef:
		return e.g.Rels[e.relID[x.ID]].Props
	}
	return nil
}

func (e *scopeEval) literalProps(ps []scopeProp, r row) (map[string]any, error) {
	out := map[string]any{}
	for _, p := range ps {
		v, err := e.eval(p.x, r)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, fmt.Errorf("%w: a null property of a created entity", ErrUnsupported)
		}
		out[p.key] = v
	}
	return out, nil
}

// maxScopeNodes bounds the graph that a statement may make.
const maxScopeNodes = 400

// create creates the elements of p that r does not bind, and binds them in r.
func (e *scopeEval) create(p *scopePath, r row) error {
	if len(e.g.Nodes) > maxScopeNodes {
		return fmt.Errorf("%w: too many nodes", ErrUnsupported)
	}
	ref := PathRef{}
	prev := -1
	for i, n := range p.nodes {
		at := len(e.g.Nodes)
		have, bound := r[n.v]
		switch node := have.(type) {
		case NodeRef:
			if e.dead[node] {
				return fmt.Errorf("%w: CREATE from a deleted node", errScopeFails)
			}
			at = e.byID[node.ID]
		case int64:
			return errScopeFails
		default:
			if bound && n.v != "" {
				return fmt.Errorf("%w: CREATE from null", ErrUnsupported)
			}
			props, err := e.literalProps(n.props, r)
			if err != nil {
				return err
			}
			e.nextID++
			e.g.Nodes = append(e.g.Nodes, ScopeGraphNode{ID: e.nextID, Label: n.label, Props: props})
			e.byID[e.nextID] = at
			if n.v != "" {
				r[n.v] = NodeRef{ID: e.nextID}
			}
		}
		ref.Nodes = append(ref.Nodes, e.g.Nodes[at].ID)
		if i > 0 {
			rel := p.rels[i-1]
			props, err := e.literalProps(rel.props, r)
			if err != nil {
				return err
			}
			e.nextID++
			g := ScopeGraphRel{ID: e.nextID, Src: prev, Dst: at, Type: rel.typ, Props: props}
			if rel.dir < 0 {
				g.Src, g.Dst = at, prev
			}
			e.relID[e.nextID] = len(e.g.Rels)
			e.g.Rels = append(e.g.Rels, g)
			ref.Rels = append(ref.Rels, e.nextID)
			if rel.v != "" {
				r[rel.v] = RelRef{ID: e.nextID}
			}
		}
		prev = at
	}
	if p.v != "" {
		r[p.v] = ref
	}
	return nil
}

// writtenVar returns the variable that a SET clause writes.
func writtenVar(c scopeClause) string {
	switch c := c.(type) {
	case *cSet:
		return c.v
	case *cSetMap:
		return c.v
	case *cLabel:
		return c.v
	}
	return ""
}

func (e *scopeEval) merge(cl *cMerge, r row) ([]row, error) {
	for _, n := range cl.path.nodes {
		have, bound := r[n.v]
		if bound && n.v != "" && (have == nil || e.dead[have]) {
			return nil, fmt.Errorf("%w: MERGE from null", ErrUnsupported)
		}
		if _, err := e.literalProps(n.props, r); err != nil {
			return nil, err
		}
	}
	for _, rel := range cl.path.rels {
		if _, err := e.literalProps(rel.props, r); err != nil {
			return nil, err
		}
	}
	var out []row
	err := e.match(r, []*scopePath{cl.path}, nil, func(m row) error {
		out = append(out, maps.Clone(m))
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The row that comes first creates and the others match, so an action on a
	// variable of the row depends on their order.
	if e.made && slices.ContainsFunc(slices.Concat(cl.onCreate, cl.onMatch), func(s scopeClause) bool { _, outer := r[writtenVar(s)]; return outer }) {
		return nil, ErrOrderDependent
	}
	sets := cl.onMatch
	if len(out) == 0 {
		e.made = true
		m := maps.Clone(r)
		if err := e.create(cl.path, m); err != nil {
			return nil, err
		}
		out, sets = []row{m}, cl.onCreate
	}
	defer func(was int) { e.row = was }(e.row)
	first := e.row
	for i, m := range out {
		if len(out) > 1 { // the matches of a row come in any order too
			e.row = -(first<<10 + i + 1)
		}
		for _, s := range sets {
			if _, err := e.updateRow(s, m); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// evalUnion evaluates each branch of a UNION over the same graph.
func (q *ScopeQuery) evalUnion(g *ScopeGraph) (*ScopeResult, error) {
	var out *ScopeResult
	seen := map[string]bool{}
	var data [][]any
	for _, cs := range q.branches() {
		res, err := (&ScopeQuery{clauses: cs}).Eval(g)
		if err != nil {
			return nil, err
		}
		if slices.Contains(res.Rows.UnorderedList, true) {
			return nil, fmt.Errorf("%w: UNION over an unordered list", ErrUnsupported)
		}
		for _, r := range res.Rows.Data {
			if k := equivKey(r); q.all || !seen[k] {
				seen[k] = true
				data = append(data, r)
			}
		}
		out = res
	}
	out.Rows.Data, out.Rows.Ordered, out.Rows.Ties = data, false, nil
	return out, nil
}

// ─── the graph a statement leaves ───────────────────────────────────────────

// ReadScopeState reads the graph of an engine through run. In a database that holds
// other data, label selects the nodes of the graph.
func ReadScopeState(label string, run func(text string) ([][]any, error)) (*ScopeGraph, error) {
	sel := ""
	if label != "" {
		sel = ":" + label
	}
	nodes, err := run("MATCH (n" + sel + ") RETURN id(n), labels(n), n.i, n.k, n.j, n.w")
	if err != nil {
		return nil, err
	}
	rels, err := run("MATCH (a" + sel + ")-[r]->(b) RETURN id(r), type(r), id(a), id(b), r.i, r.k, r.j, r.w")
	if err != nil {
		return nil, err
	}
	props := func(cells []any) map[string]any {
		out := map[string]any{}
		for i, k := range []string{"i", "k", "j", "w"} {
			if cells[i] != nil {
				out[k] = cells[i]
			}
		}
		return out
	}
	number := func(v any) uint64 {
		i, _ := v.(int64)
		return uint64(i) //nolint:gosec // G115: an identity is not negative
	}
	g := &ScopeGraph{}
	at := map[uint64]int{}
	for _, r := range nodes {
		var labels []string
		ls, _ := r[1].([]any)
		for _, l := range ls {
			if s, _ := l.(string); s != label {
				labels = append(labels, s)
			}
		}
		slices.Sort(labels)
		at[number(r[0])] = len(g.Nodes)
		g.Nodes = append(g.Nodes, ScopeGraphNode{ID: number(r[0]), Label: strings.Join(labels, ":"), Props: props(r[2:])})
	}
	for _, r := range rels {
		typ, _ := r[1].(string)
		g.Rels = append(g.Rels, ScopeGraphRel{ID: number(r[0]), Type: typ, Src: at[number(r[2])], Dst: at[number(r[3])], Props: props(r[4:])})
	}
	return g, nil
}

// scopeNaming names the entities of a graph alike on both sides: one that the
// statement did not create by its identity, a created one by its content.
type scopeNaming map[any]string

func nameEntities(before, after *ScopeGraph) (names scopeNaming, content []string) {
	names = scopeNaming{}
	old := map[any]bool{}
	for _, n := range before.Nodes {
		old[NodeRef{ID: n.ID}] = true
	}
	for _, r := range before.Rels {
		old[RelRef{ID: r.ID}] = true
	}
	for _, n := range after.Nodes {
		ref := NodeRef{ID: n.ID}
		sig := ":" + n.Label + " " + Render(n.Props)
		if names[ref] = Render(ref); !old[ref] {
			names[ref] = "created(" + sig + ")"
		}
		content = append(content, names[ref]+sig)
	}
	for _, r := range after.Rels {
		ref := RelRef{ID: r.ID}
		src, dst := names[NodeRef{ID: after.Nodes[r.Src].ID}], names[NodeRef{ID: after.Nodes[r.Dst].ID}]
		sig := src + "-[:" + r.Type + " " + Render(r.Props) + "]->" + dst
		if names[ref] = Render(ref); !old[ref] {
			names[ref] = "created(" + sig + ")"
		}
		content = append(content, names[ref]+sig)
	}
	slices.Sort(content)
	return names, content
}

// rename replaces the entities of a value by their names.
func (n scopeNaming) rename(v any) any {
	switch v := v.(type) {
	case NodeRef, RelRef:
		if name, ok := n[v]; ok {
			return Other{Kind: "entity", Text: name}
		}
		return Other{Kind: "entity", Text: "deleted"}
	case PathRef:
		out := []any{Other{Kind: "path"}}
		for i, id := range v.Nodes {
			if i > 0 {
				out = append(out, n.rename(RelRef{ID: v.Rels[i-1]}))
			}
			out = append(out, n.rename(NodeRef{ID: id}))
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = n.rename(x)
		}
		return out
	}
	return v
}

func (n scopeNaming) renameRows(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, r := range rows {
		out[i] = make([]any, len(r))
		for j, v := range r {
			out[i][j] = n.rename(v)
		}
	}
	return out
}

// ─── generation ─────────────────────────────────────────────────────────────

func (g *scopeGen) literal() scopeExpr {
	if ints := g.named(tyInt); len(ints) > 0 && g.chance(30) {
		return xVar(pickOf(g.r, ints...))
	}
	return xInt(1 + g.r.IntN(3))
}

func (g *scopeGen) someProps(percent int) []scopeProp {
	if !g.chance(percent) {
		return nil
	}
	return []scopeProp{{key: pickOf(g.r, "k", "j", "w"), x: g.literal()}}
}

// newPath draws the path of CREATE or MERGE.
func (g *scopeGen) newPath(maxHops int) *scopePath {
	p := &scopePath{}
	hops := g.r.IntN(maxHops + 1)
	bound := g.named(tyNode)
	added := map[string]scopeType{}
	node := func() {
		n := &scopeNode{}
		if hops > 0 && len(bound) > 0 && g.chance(60) {
			n.v = pickOf(g.r, bound...)
		} else {
			if v := g.fresh(tyNode); g.chance(60) && added[v] == tyAny {
				n.v, added[v] = v, tyNode
			}
			if g.chance(70) {
				n.label = pickOf(g.r, "A", "B")
			}
			n.props = g.someProps(60)
		}
		p.nodes = append(p.nodes, n)
	}
	node()
	for range hops {
		r := &scopeRel{dir: pickOf(g.r, 1, -1), typ: pickOf(g.r, "R", "S"), props: g.someProps(30)}
		if v := g.fresh(tyRel); g.chance(50) && added[v] == tyAny {
			r.v, added[v] = v, tyRel
		}
		p.rels = append(p.rels, r)
		node()
	}
	if v := g.fresh(tyPath); g.chance(12) && added[v] == tyAny {
		p.v, added[v] = v, tyPath
	}
	maps.Copy(g.vars, added)
	return p
}

// action draws what ON CREATE or ON MATCH does, or nil.
func (g *scopeGen) action() scopeClause {
	entities := append(g.named(tyNode), g.named(tyRel)...)
	if len(entities) == 0 {
		return nil
	}
	if g.chance(50) {
		return g.oneSet()
	}
	c := g.mapOrLabel(entities)
	if l, ok := c.(*cLabel); ok {
		l.remove = false
	}
	return c
}

// foreachWrite draws a FOREACH that creates or merges, over one list or another.
func (g *scopeGen) foreachWrite() scopeClause {
	x, t := g.list()
	if x == nil {
		return nil
	}
	c := &cForeach{v: g.compVar(elemOf[t]), list: x}
	in := g.inner()
	in.vars[c.v] = elemOf[t]
	for range 1 + g.r.IntN(2) {
		if u := in.update(); u != nil {
			c.body = append(c.body, u)
		}
	}
	return c
}

func (g *scopeGen) oneSet() scopeClause {
	entities := append(g.named(tyNode), g.named(tyRel)...)
	if len(entities) == 0 {
		return nil
	}
	return &cSet{v: pickOf(g.r, entities...), key: pickOf(g.r, "k", "j", "w"), x: g.literal()}
}

// mapOrLabel draws SET v = map, SET v += map, SET v:label or REMOVE v:label.
func (g *scopeGen) mapOrLabel(entities []string) scopeClause {
	if nodes := g.named(tyNode); len(nodes) > 0 && g.chance(40) {
		return &cLabel{v: pickOf(g.r, nodes...), label: pickOf(g.r, "A", "B"), remove: g.chance(50)}
	}
	c := &cSetMap{v: pickOf(g.r, entities...), add: g.chance(50)}
	if g.chance(30) {
		c.from = pickOf(g.r, entities...)
		return c
	}
	for _, k := range []string{"k", "j", "w"} {
		if g.chance(45) {
			x := g.literal()
			if g.chance(25) {
				x = xNull{}
			}
			c.props = append(c.props, scopeProp{key: k, x: x})
		}
	}
	return c
}

// update draws one updating clause, or nil.
func (g *scopeGen) update() scopeClause {
	entities := append(g.named(tyNode), g.named(tyRel)...)
	switch n := g.r.IntN(10); {
	case n < 2:
		c := &cCreate{paths: []*scopePath{g.newPath(2)}}
		if g.chance(35) {
			c.paths = append(c.paths, g.newPath(2))
		}
		return c
	case n < 5:
		c := &cMerge{path: g.newPath(1)}
		for _, r := range c.path.rels {
			if g.chance(35) {
				r.dir = 0
			}
		}
		if s := g.action(); s != nil && g.chance(50) {
			c.onCreate = []scopeClause{s}
		}
		if s := g.action(); s != nil && g.chance(50) {
			c.onMatch = []scopeClause{s}
		}
		return c
	case len(entities) == 0:
		return nil
	case n < 6:
		return g.oneSet()
	case n < 7:
		return g.mapOrLabel(entities)
	case n < 8:
		return &cRemove{v: pickOf(g.r, entities...), key: pickOf(g.r, "k", "j")}
	case n < 9:
		c := &cDelete{v: pickOf(g.r, entities...)}
		c.detach = g.vars[c.v] == tyNode && g.chance(90)
		return c
	}
	if g.chance(50) {
		return g.foreachWrite()
	}
	return g.foreach()
}

// genUnion draws a UNION of two small reads that return the same columns.
func genUnion(r *rand.Rand) *ScopeQuery {
	columns := []string{"u", "v"}[:1+r.IntN(2)]
	branch := func() *ScopeQuery {
		g := &scopeGen{r: r, vars: scopeVars{}}
		q := &ScopeQuery{}
		for i := range 1 + r.IntN(2) {
			q.clauses = append(q.clauses, g.clause(i == 0, q.clauses)...)
		}
		ret := &cProj{ret: true, distinct: g.chance(10), skip: -1, limit: -1}
		for _, c := range columns {
			x := g.integer(1)
			if vs := g.named(tyNode); len(vs) > 0 && g.chance(30) {
				x = xVar(pickOf(r, vs...))
			}
			ret.items = append(ret.items, scopeItem{x: x, alias: c})
		}
		if g.chance(30) {
			ret.order = []scopeSort{{x: g.integer(0), desc: g.chance(40)}}
			if g.chance(60) {
				ret.limit = 1 + r.IntN(2)
			}
		}
		q.clauses = append(q.clauses, ret)
		return q
	}
	return branch().Union(branch(), r.IntN(2) == 0)
}

// innerWith draws a WITH inside a subquery: it keeps, renames or drops the variables
// of the body, and the outer ones stay visible.
func (g *scopeGen) innerWith(outer scopeVars) *cProj {
	c := &cProj{skip: -1, limit: -1, distinct: g.chance(15)}
	inner := maps.Clone(g.vars)
	maps.DeleteFunc(inner, func(v string, _ scopeType) bool { _, o := outer[v]; return o })
	next := maps.Clone(outer)
	for _, v := range slices.Sorted(maps.Keys(inner)) {
		if !g.chance(50) {
			g.dropped = append(slices.Clone(g.dropped), v)
			continue
		}
		alias := v
		if g.chance(30) {
			alias = g.fresh(inner[v])
		}
		if next[alias] == tyAny {
			c.items = append(c.items, scopeItem{x: xVar(v), alias: alias})
			next[alias] = inner[v]
		}
	}
	if len(c.items) == 0 {
		alias := g.fresh(tyInt)
		c.items = []scopeItem{{x: xInt(1), alias: alias}}
		next[alias] = tyInt
	}
	g.vars = next
	return c
}

// ─── reduction ──────────────────────────────────────────────────────────────

func reduceSets(sets []scopeClause) [][]scopeClause { return reduceSlice(sets, reduceUpdate) }

func reduceUpdate(c scopeClause) []scopeClause {
	var out []scopeClause
	switch c := c.(type) {
	case *cCreate:
		for _, ps := range reduceSlice(c.paths, reducePath) {
			if len(ps) > 0 {
				out = append(out, &cCreate{paths: ps})
			}
		}
	case *cSetMap:
		for _, ps := range reduceProps(c.props) {
			out = append(out, with(c, func(c *cSetMap) { c.props = ps }))
		}
		if c.from != "" {
			out = append(out, with(c, func(c *cSetMap) { c.from = "" }))
		}
	case *cMerge:
		for _, p := range reducePath(c.path) {
			out = append(out, with(c, func(c *cMerge) { c.path = p }))
		}
		for _, s := range reduceSets(c.onCreate) {
			out = append(out, with(c, func(c *cMerge) { c.onCreate = s }))
		}
		for _, s := range reduceSets(c.onMatch) {
			out = append(out, with(c, func(c *cMerge) { c.onMatch = s }))
		}
	case *cSet:
		if _, lit := c.x.(xInt); !lit {
			out = append(out, &cSet{v: c.v, key: c.key, x: xInt(1)})
		}
	}
	return out
}

// reductions returns the statements that are one step smaller: for a UNION, each
// branch alone, and the union with one branch reduced.
func (q *ScopeQuery) reductions() []*ScopeQuery {
	if len(q.union) == 0 {
		smaller := reduceSlice(q.clauses, reduceClause)
		out := make([]*ScopeQuery, len(smaller))
		for i, cs := range smaller {
			out[i] = &ScopeQuery{clauses: cs}
		}
		return out
	}
	var out []*ScopeQuery
	bs := q.branches()
	for i, b := range bs {
		out = append(out, &ScopeQuery{clauses: b})
		for _, cs := range reduceSlice(b, reduceClause) {
			c := slices.Clone(bs)
			c[i] = cs
			out = append(out, &ScopeQuery{clauses: c[0], union: c[1:], all: q.all})
		}
	}
	return out
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// moreOrders is the number of row orders tried once an engine has given another answer
// to a statement that writes.
const moreOrders = 16

// dependsOnOrder reports whether another order of the rows than those of Eval gives
// another answer than want.
func (q *ScopeQuery) dependsOnOrder(g *ScopeGraph, want *ScopeResult) bool {
	if !q.Writes() || len(q.union) > 0 {
		return false
	}
	for order := rowOrders; order < rowOrders+moreOrders; order++ {
		other, err := q.evalOrder(g, order)
		if err != nil || want.Judge(other.Rows.Columns, other.Rows.Data, other.Final, nil) != nil {
			return true
		}
	}
	return false
}
