package cyphergen

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// scope_ir.go — the statements of the scope profile (rmp #3856): a tree of
// their own, written to Cypher by String and read by the evaluator
// (scope_eval.go), so that neither depends on the engine's parser. The profile
// draws the shapes that bind, drop, shadow and reuse variables.

// scopeWriter collects a statement's text. label, when set, is added to every
// node pattern.
type scopeWriter struct {
	text  strings.Builder
	label string
}

func (w *scopeWriter) put(s string) { w.text.WriteString(s) }

func (w *scopeWriter) String() string { return w.text.String() }

// scopeExpr is an expression of the scope profile.
type scopeExpr interface{ write(b *scopeWriter) }

type (
	xInt   int64
	xNull  struct{}
	xVar   string
	xProp  struct{ v, key string }
	xLabel struct{ v, label string }
	xBin   struct {
		op   string
		l, r scopeExpr
	}
	xNot    struct{ x scopeExpr }
	xIsNull struct {
		x   scopeExpr
		not bool
	}
	// xFn is id, length, size, nodes, relationships, type or coalesce.
	xFn struct {
		name string
		args []scopeExpr
	}
	xList []scopeExpr
	// xComp is [v IN src WHERE where | out]; where may be nil.
	xComp struct {
		v               string
		src, where, out scopeExpr
	}
	// xQuant is any, all, none or single: kind(v IN src WHERE where).
	xQuant struct {
		kind, v    string
		src, where scopeExpr
	}
	// xPatComp is [path WHERE where | out]; where may be nil.
	xPatComp struct {
		path       *scopePath
		where, out scopeExpr
	}
	xPattern struct{ path *scopePath }
	// xSub is EXISTS { body } or COUNT { body }; the body has no RETURN.
	xSub struct {
		kind string
		body []scopeClause
	}
	// xAgg is an aggregate; a nil arg is count(*).
	xAgg struct {
		name     string
		distinct bool
		arg      scopeExpr
	}
)

type scopeProp struct {
	key string
	x   scopeExpr
}

type scopeNode struct {
	v, label string
	props    []scopeProp
}

// scopeRel is a relationship pattern. A variable-length one whose variable is
// bound, to the list it must follow, is written [rs*]: lo is negative.
type scopeRel struct {
	v, typ string
	dir    int // 1 right, -1 left, 0 undirected
	varlen bool
	lo, hi int
	props  []scopeProp
}

// scopePath is a path pattern: nodes[i], rels[i], nodes[i+1], …
type scopePath struct {
	v     string
	nodes []*scopeNode
	rels  []*scopeRel
	// writes marks the path of CREATE or MERGE; bound, set by the checker, holds
	// the node variables that are in scope before it, which take no label.
	writes bool
	bound  map[string]bool
}

type scopeClause interface{ write(b *scopeWriter) }

type scopeItem struct {
	x     scopeExpr
	alias string
}

type scopeSort struct {
	x    scopeExpr
	desc bool
}

type (
	cMatch struct {
		optional bool
		paths    []*scopePath
		where    scopeExpr
	}
	// cProj is WITH, or RETURN when ret is set. skip and limit are absent when
	// negative.
	cProj struct {
		ret, distinct, star bool
		items               []scopeItem
		order               []scopeSort
		skip, limit         int
		where               scopeExpr
	}
	cUnwind struct {
		x scopeExpr
		v string
	}
	// cCall is CALL { WITH imports body }. A body that ends with a RETURN adds its
	// columns; one that ends with a write leaves the rows as they are.
	cCall struct {
		imports []string
		body    []scopeClause
	}
	cSet struct {
		v, key string
		x      scopeExpr
	}
	cForeach struct {
		v    string
		list scopeExpr
		body []scopeClause // updating clauses
	}
)

// ScopeQuery is one statement of the scope profile.
type ScopeQuery struct {
	clauses []scopeClause
	union   [][]scopeClause // the further branches of a UNION, or of a UNION ALL
	all     bool
}

// String returns the statement's Cypher text.
func (q *ScopeQuery) String() string {
	return q.LabelledString("")
}

// LabelledString returns the text with label on every node pattern, so that the
// statement sees the nodes of one graph in a database that holds others.
func (q *ScopeQuery) LabelledString(label string) string {
	b := scopeWriter{label: label}
	writeClauses(&b, q.clauses)
	for _, cs := range q.union {
		b.put(" UNION ")
		if q.all {
			b.put("ALL ")
		}
		writeClauses(&b, cs)
	}
	return b.String()
}

// Writes reports whether the statement has an updating clause.
func (q *ScopeQuery) Writes() bool {
	return slices.ContainsFunc(q.clauses, writesGraph)
}

// writesGraph reports an updating clause, or a CALL whose body holds one.
func writesGraph(c scopeClause) bool {
	if call, ok := c.(*cCall); ok {
		return slices.ContainsFunc(call.body, writesGraph)
	}
	return isUpdate(c)
}

func isUpdate(c scopeClause) bool {
	switch c.(type) {
	case *cSet, *cForeach, *cCreate, *cMerge, *cRemove, *cDelete, *cSetMap, *cLabel:
		return true
	}
	return false
}

func writeClauses(b *scopeWriter, cs []scopeClause) {
	for i, c := range cs {
		if i > 0 {
			b.put(" ")
		}
		c.write(b)
	}
}

func exprText(x scopeExpr) string {
	var b scopeWriter
	x.write(&b)
	return b.String()
}

func (x xInt) write(b *scopeWriter)   { b.put(strconv.FormatInt(int64(x), 10)) }
func (xNull) write(b *scopeWriter)    { b.put("null") }
func (x xVar) write(b *scopeWriter)   { b.put(string(x)) }
func (x xProp) write(b *scopeWriter)  { b.put(x.v + "." + x.key) }
func (x xLabel) write(b *scopeWriter) { b.put(x.v + ":" + x.label) }

// operand writes x, in parentheses when it is an operator expression.
func operand(b *scopeWriter, x scopeExpr) {
	switch x.(type) {
	case *xBin, *xNot, *xIsNull, xLabel, *xNeg:
		b.put("(")
		x.write(b)
		b.put(")")
	default:
		x.write(b)
	}
}

func (x *xBin) write(b *scopeWriter) {
	operand(b, x.l)
	b.put(" " + x.op + " ")
	operand(b, x.r)
}

func (x *xNot) write(b *scopeWriter) {
	b.put("NOT ")
	operand(b, x.x)
}

func (x *xIsNull) write(b *scopeWriter) {
	operand(b, x.x)
	if x.not {
		b.put(" IS NOT NULL")
	} else {
		b.put(" IS NULL")
	}
}

func writeList(b *scopeWriter, xs []scopeExpr) {
	for i, x := range xs {
		if i > 0 {
			b.put(", ")
		}
		x.write(b)
	}
}

func (x *xFn) write(b *scopeWriter) {
	b.put(x.name + "(")
	writeList(b, x.args)
	b.put(")")
}

func (x xList) write(b *scopeWriter) {
	b.put("[")
	writeList(b, x)
	b.put("]")
}

func writeWhere(b *scopeWriter, x scopeExpr) {
	if x != nil {
		b.put(" WHERE ")
		x.write(b)
	}
}

func (x *xComp) write(b *scopeWriter) {
	b.put("[" + x.v + " IN ")
	x.src.write(b)
	writeWhere(b, x.where)
	b.put(" | ")
	x.out.write(b)
	b.put("]")
}

func (x *xQuant) write(b *scopeWriter) {
	b.put(x.kind + "(" + x.v + " IN ")
	x.src.write(b)
	writeWhere(b, x.where)
	b.put(")")
}

func (x *xPatComp) write(b *scopeWriter) {
	b.put("[")
	x.path.write(b)
	writeWhere(b, x.where)
	b.put(" | ")
	x.out.write(b)
	b.put("]")
}

func (x *xPattern) write(b *scopeWriter) { x.path.write(b) }

func (x *xSub) write(b *scopeWriter) {
	b.put(x.kind + " { ")
	writeClauses(b, x.body)
	if slices.ContainsFunc(x.body, func(c scopeClause) bool { _, ok := c.(*cProj); return ok }) {
		b.put(" RETURN 1 AS z0") // the grammar asks for it after a WITH
	}
	b.put(" }")
}

func (x *xAgg) write(b *scopeWriter) {
	b.put(x.name + "(")
	if x.distinct {
		b.put("DISTINCT ")
	}
	if x.arg == nil {
		b.put("*")
	} else {
		x.arg.write(b)
	}
	if strings.HasPrefix(x.name, "percentile") {
		b.put(", 0.5")
	}
	b.put(")")
}

func writeProps(b *scopeWriter, ps []scopeProp) {
	if len(ps) == 0 {
		return
	}
	b.put(" {")
	for i, p := range ps {
		if i > 0 {
			b.put(", ")
		}
		b.put(p.key + ": ")
		p.x.write(b)
	}
	b.put("}")
}

func (p *scopePath) write(b *scopeWriter) {
	named := map[string]bool{}
	if p.v != "" {
		b.put(p.v + " = ")
	}
	for i, n := range p.nodes {
		if i > 0 {
			p.rels[i-1].write(b)
		}
		b.put("(" + n.v)
		if n.label != "" {
			b.put(":" + n.label)
		}
		if b.label != "" && (!p.writes || n.v == "" || !p.bound[n.v] && !named[n.v]) {
			b.put(":" + b.label)
		}
		named[n.v] = true
		writeProps(b, n.props)
		b.put(")")
	}
}

func (r *scopeRel) write(b *scopeWriter) {
	if r.dir < 0 {
		b.put("<")
	}
	b.put("-[" + r.v)
	if r.typ != "" {
		b.put(":" + r.typ)
	}
	if r.varlen && r.lo < 0 {
		b.put("*")
	} else if r.varlen {
		b.put(fmt.Sprintf("*%d..%d", r.lo, r.hi))
	}
	writeProps(b, r.props)
	b.put("]-")
	if r.dir > 0 {
		b.put(">")
	}
}

func (c *cMatch) write(b *scopeWriter) {
	if c.optional {
		b.put("OPTIONAL ")
	}
	b.put("MATCH ")
	for i, p := range c.paths {
		if i > 0 {
			b.put(", ")
		}
		p.write(b)
	}
	writeWhere(b, c.where)
}

func (c *cProj) write(b *scopeWriter) {
	if c.ret {
		b.put("RETURN ")
	} else {
		b.put("WITH ")
	}
	if c.distinct {
		b.put("DISTINCT ")
	}
	if c.star {
		b.put("*")
	}
	for i, it := range c.items {
		if i > 0 || c.star {
			b.put(", ")
		}
		it.x.write(b)
		if v, ok := it.x.(xVar); !ok || string(v) != it.alias {
			b.put(" AS " + it.alias)
		}
	}
	for i, s := range c.order {
		if i == 0 {
			b.put(" ORDER BY ")
		} else {
			b.put(", ")
		}
		s.x.write(b)
		if s.desc {
			b.put(" DESC")
		}
	}
	if c.skip >= 0 {
		b.put(fmt.Sprintf(" SKIP %d", c.skip))
	}
	if c.limit >= 0 {
		b.put(fmt.Sprintf(" LIMIT %d", c.limit))
	}
	writeWhere(b, c.where)
}

func (c *cUnwind) write(b *scopeWriter) {
	b.put("UNWIND ")
	c.x.write(b)
	b.put(" AS " + c.v)
}

func (c *cCall) write(b *scopeWriter) {
	b.put("CALL { ")
	if len(c.imports) > 0 {
		b.put("WITH " + strings.Join(c.imports, ", ") + " ")
	}
	writeClauses(b, c.body)
	b.put(" }")
}

func (c *cSet) write(b *scopeWriter) {
	b.put("SET " + c.v + "." + c.key + " = ")
	c.x.write(b)
}

func (c *cForeach) write(b *scopeWriter) {
	b.put("FOREACH (" + c.v + " IN ")
	c.list.write(b)
	b.put(" | ")
	for i, s := range c.body {
		if i > 0 {
			b.put(" ")
		}
		s.write(b)
	}
	b.put(")")
}

// ScopeGraph is a small graph the scope profile is evaluated over. A property is an
// int64 or a float64.
type ScopeGraph struct {
	Nodes []ScopeGraphNode
	Rels  []ScopeGraphRel
}

// ScopeGraphNode is a node of a ScopeGraph. ID is the engine's identity.
type ScopeGraphNode struct {
	ID    uint64
	Label string
	Props map[string]any
}

// ScopeGraphRel is a relationship of a ScopeGraph; Src and Dst index Nodes.
type ScopeGraphRel struct {
	ID       uint64
	Src, Dst int
	Type     string
	Props    map[string]any
}

func scopeNumber(v any) string {
	switch v := v.(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return floatLit(v)
	}
	return "null"
}

func propsMapText(m map[string]any) string {
	parts := make([]string, 0, len(m))
	for _, k := range []string{"i", "k", "j", "w"} {
		if v, ok := m[k]; ok {
			parts = append(parts, k+": "+scopeNumber(v))
		}
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// CreateText returns the CREATE statement that builds the graph.
func (g *ScopeGraph) CreateText() string { return g.LabelledCreateText("") }

// LabelledCreateText is CreateText with label on every node.
func (g *ScopeGraph) LabelledCreateText(label string) string {
	if label != "" {
		label = ":" + label
	}
	parts := make([]string, 0, len(g.Nodes)+len(g.Rels))
	for i, n := range g.Nodes {
		parts = append(parts, fmt.Sprintf("(n%d:%s%s %s)", i, n.Label, label, propsMapText(n.Props)))
	}
	for _, r := range g.Rels {
		parts = append(parts, fmt.Sprintf("(n%d)-[:%s %s]->(n%d)", r.Src, r.Type, propsMapText(r.Props), r.Dst))
	}
	return "CREATE " + strings.Join(parts, ", ")
}
