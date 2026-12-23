package cyphergen

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// scope_parse.go — reads a hand-written statement into the scope profile. The
// generator does not use it.

// ParseScope returns the statement that text spells, or an error when text is
// outside the scope profile.
func ParseScope(text string) (q *ScopeQuery, err error) {
	tree, err := parser.Parse(text)
	if err != nil {
		return nil, err
	}
	p := &scopeParser{}
	switch tree := tree.(type) {
	case *ast.SingleQuery:
		q = &ScopeQuery{clauses: p.query(tree)}
	case *ast.MultiQuery:
		q = &ScopeQuery{clauses: p.query(tree.Parts[0]), all: tree.All}
		for _, part := range tree.Parts[1:] {
			q.union = append(q.union, p.query(part))
		}
	default:
		return nil, fmt.Errorf("%w: %T", errScopeIll, tree)
	}
	if p.err != nil {
		return nil, p.err
	}
	if _, _, ok := q.check(); !ok {
		return nil, fmt.Errorf("%w: %s", errScopeIll, q)
	}
	return q, nil
}

type scopeParser struct{ err error }

func (p *scopeParser) fail(what any) {
	if p.err == nil {
		p.err = fmt.Errorf("%w: %T", errScopeIll, what)
	}
}

func (p *scopeParser) query(sq *ast.SingleQuery) []scopeClause {
	nodes := make([]ast.Node, 0, len(sq.ReadingClauses)+len(sq.UpdatingClauses))
	for _, c := range sq.ReadingClauses {
		nodes = append(nodes, c)
	}
	for _, c := range sq.UpdatingClauses {
		nodes = append(nodes, c)
	}
	slices.SortStableFunc(nodes, func(a, b ast.Node) int { return cmp.Compare(clausePos(a), clausePos(b)) })
	var out []scopeClause
	for _, n := range nodes {
		out = append(out, p.clause(n))
	}
	if sq.Return != nil {
		out = append(out, p.projection(sq.Return.Projection, nil, true))
	}
	return out
}

func (p *scopeParser) clause(n ast.Node) scopeClause {
	switch n := n.(type) {
	case *ast.Match:
		return &cMatch{paths: p.paths(n.Pattern), where: p.where(n.Where)}
	case *ast.OptionalMatch:
		return &cMatch{optional: true, paths: p.paths(n.Pattern), where: p.where(n.Where)}
	case *ast.With:
		return p.projection(n.Projection, n.Where, false)
	case *ast.Unwind:
		return &cUnwind{x: p.expr(n.Expr), v: n.Variable}
	case *ast.CallSubquery:
		return p.call(n)
	case *ast.Set:
		if c := p.setMapOrLabel(n); c != nil {
			return c
		}
		return p.set(n)
	case *ast.Create:
		return &cCreate{paths: p.paths(n.Pattern)}
	case *ast.Merge:
		c := &cMerge{path: p.path(n.Pattern)}
		for _, it := range n.OnCreate {
			c.onCreate = append(c.onCreate, p.clause(&ast.Set{Items: []*ast.SetItem{it}}))
		}
		for _, it := range n.OnMatch {
			c.onMatch = append(c.onMatch, p.clause(&ast.Set{Items: []*ast.SetItem{it}}))
		}
		return c
	case *ast.Remove:
		if len(n.Items) == 1 && len(n.Items[0].Labels) == 1 {
			if v, ok := n.Items[0].Target.(*ast.Variable); ok {
				return &cLabel{v: v.Name, label: n.Items[0].Labels[0], remove: true}
			}
		}
		if len(n.Items) == 1 && n.Items[0].Target != nil {
			if t, ok := p.expr(n.Items[0].Target).(xProp); ok {
				return &cRemove{v: t.v, key: t.key}
			}
		}
	case *ast.Delete:
		if v, ok := p.expr(n.Expressions[0]).(xVar); ok && len(n.Expressions) == 1 {
			return &cDelete{v: string(v)}
		}
	case *ast.DetachDelete:
		if v, ok := p.expr(n.Expressions[0]).(xVar); ok && len(n.Expressions) == 1 {
			return &cDelete{v: string(v), detach: true}
		}
	case *ast.Foreach:
		c := &cForeach{v: n.Var, list: p.expr(n.Expr)}
		for _, u := range n.Body {
			c.body = append(c.body, p.clause(u))
		}
		return c
	}
	p.fail(n)
	return &cMatch{}
}

func (p *scopeParser) call(n *ast.CallSubquery) scopeClause {
	sq, ok := n.Query.(*ast.SingleQuery)
	if !ok {
		p.fail(n)
		return &cCall{}
	}
	c := &cCall{body: p.query(sq)}
	if w, ok := c.body[0].(*cProj); ok && !w.ret {
		for _, it := range w.items {
			c.imports = append(c.imports, it.alias)
		}
		c.body = c.body[1:]
	}
	return c
}

// setMapOrLabel returns nil for a SET of one property.
func (p *scopeParser) setMapOrLabel(s *ast.Set) scopeClause {
	if len(s.Items) != 1 {
		return nil
	}
	it := s.Items[0]
	v, ok := it.Target.(*ast.Variable)
	if !ok {
		return nil
	}
	if len(it.Labels) == 1 {
		return &cLabel{v: v.Name, label: it.Labels[0]}
	}
	c := &cSetMap{v: v.Name, add: it.Operator == "+="}
	if from, ok := it.Value.(*ast.Variable); ok {
		c.from = from.Name
	} else {
		c.props = p.props(it.Value)
	}
	return c
}

func (p *scopeParser) set(s *ast.Set) *cSet {
	if len(s.Items) == 1 && s.Items[0].Operator == "=" {
		if t, ok := p.expr(s.Items[0].Target).(xProp); ok {
			return &cSet{v: t.v, key: t.key, x: p.expr(s.Items[0].Value)}
		}
	}
	p.fail(s)
	return &cSet{}
}

func (p *scopeParser) where(w *ast.Where) scopeExpr {
	if w == nil {
		return nil
	}
	return p.expr(w.Predicate)
}

func (p *scopeParser) opt(x ast.Expression) scopeExpr {
	if x == nil {
		return nil
	}
	return p.expr(x)
}

func (p *scopeParser) projection(n *ast.Projection, where *ast.Where, ret bool) *cProj {
	c := &cProj{ret: ret, distinct: n.Distinct, star: n.All, skip: p.count(n.Skip), limit: p.count(n.Limit), where: p.where(where)}
	for i, it := range n.Items {
		x := p.expr(it.Expr)
		item := scopeItem{x: x, alias: fmt.Sprintf("col%d", i)}
		if v, ok := x.(xVar); ok {
			item.alias = string(v)
		}
		if it.Alias != nil {
			item.alias = *it.Alias
		}
		c.items = append(c.items, item)
	}
	for _, s := range n.OrderBy {
		c.order = append(c.order, scopeSort{x: p.expr(s.Expr), desc: s.Descending})
	}
	return c
}

func (p *scopeParser) count(x ast.Expression) int {
	if x == nil {
		return -1
	}
	if i, ok := x.(*ast.IntLiteral); ok && i.Value >= 0 && i.Value < math.MaxInt32 {
		return int(i.Value)
	}
	p.fail(x)
	return -1
}

func (p *scopeParser) paths(pat *ast.Pattern) []*scopePath {
	out := make([]*scopePath, 0, len(pat.Paths))
	for _, pp := range pat.Paths {
		out = append(out, p.path(pp))
	}
	return out
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (p *scopeParser) path(pp *ast.PathPattern) *scopePath {
	out := &scopePath{v: text(pp.Variable)}
	if pp.Shortest != ast.ShortestNone {
		p.fail(pp)
	}
	for el := pp.Head; el != nil; el = el.Next {
		if r := el.Relationship; r != nil {
			out.rels = append(out.rels, p.rel(r))
		}
		n := &scopeNode{v: text(el.Node.Variable), props: p.props(el.Node.Properties)}
		if len(el.Node.Labels) > 0 {
			n.label = el.Node.Labels[0]
		}
		if len(el.Node.Labels) > 1 {
			p.fail(el.Node)
		}
		out.nodes = append(out.nodes, n)
	}
	return out
}

func (p *scopeParser) rel(r *ast.RelationshipPattern) *scopeRel {
	out := &scopeRel{v: text(r.Variable), props: p.props(r.Properties)}
	switch r.Direction {
	case ast.RelDirectionOutgoing:
		out.dir = 1
	case ast.RelDirectionIncoming:
		out.dir = -1
	}
	if len(r.Types) > 0 {
		out.typ = r.Types[0]
	}
	if len(r.Types) > 1 {
		p.fail(r)
	}
	if r.Range != nil {
		out.varlen, out.lo, out.hi = true, -1, -1
		if r.Range.Max != nil {
			out.lo, out.hi = 1, int(*r.Range.Max)
			if r.Range.Min != nil {
				out.lo = int(*r.Range.Min)
			}
		} else if r.Range.Min != nil {
			p.fail(r)
		}
	}
	return out
}

func (p *scopeParser) props(x ast.Expression) []scopeProp {
	if x == nil {
		return nil
	}
	m, ok := x.(*ast.MapLiteral)
	if !ok {
		p.fail(x)
		return nil
	}
	var out []scopeProp
	for i, k := range m.Keys {
		out = append(out, scopeProp{key: k, x: p.expr(m.Values[i])})
	}
	return out
}

func (p *scopeParser) exprs(xs []ast.Expression) []scopeExpr {
	out := make([]scopeExpr, len(xs))
	for i, x := range xs {
		out[i] = p.expr(x)
	}
	return out
}

func (p *scopeParser) expr(x ast.Expression) scopeExpr {
	switch x := x.(type) {
	case *ast.IntLiteral:
		return xInt(x.Value)
	case *ast.NullLiteral:
		return xNull{}
	case *ast.StringLiteral:
		return strLit(x.Value)
	case *ast.FloatLiteral:
		return xLit{text: strconv.FormatFloat(x.Value, 'f', -1, 64), v: x.Value}
	case *ast.BoolLiteral:
		return xLit{text: strconv.FormatBool(x.Value), v: x.Value}
	case *ast.MapLiteral:
		if len(x.Keys) == 1 {
			if v, ok := x.Values[0].(*ast.IntLiteral); ok {
				return xLit{text: "{" + x.Keys[0] + ": " + strconv.FormatInt(v.Value, 10) + "}", v: map[string]any{x.Keys[0]: v.Value}}
			}
		}
	case *ast.Variable:
		return xVar(x.Name)
	case *ast.Property:
		if v, ok := x.Receiver.(*ast.Variable); ok {
			return xProp{v: v.Name, key: x.Key}
		}
	case *ast.LabelPredicate:
		if v, ok := x.Receiver.(*ast.Variable); ok && len(x.Labels) == 1 {
			return xLabel{v: v.Name, label: x.Labels[0]}
		}
	case *ast.BinaryOp:
		return &xBin{op: x.Operator, l: p.expr(x.Left), r: p.expr(x.Right)}
	case *ast.UnaryOp:
		switch x.Operator {
		case "NOT":
			return &xNot{x: p.expr(x.Operand)}
		case "-":
			return &xNeg{x: p.expr(x.Operand)}
		case "IS NULL", "IS NOT NULL":
			return &xIsNull{x: p.expr(x.Operand), not: x.Operator == "IS NOT NULL"}
		}
	case *ast.ListLiteral:
		return xList(p.exprs(x.Elements))
	case *ast.ListComprehension:
		if x.Projection == nil {
			return &xComp{v: x.Variable, src: p.expr(x.Source), where: p.opt(x.Predicate), out: xVar(x.Variable)}
		}
		return &xComp{v: x.Variable, src: p.expr(x.Source), where: p.opt(x.Predicate), out: p.expr(x.Projection)}
	case *ast.PatternComprehension:
		path := p.path(x.Pattern)
		if x.Variable != nil {
			path.v = *x.Variable
		}
		return &xPatComp{path: path, where: p.opt(x.Predicate), out: p.expr(x.Projection)}
	case *ast.PathPattern:
		return &xPattern{path: p.path(x)}
	case *ast.ExistsSubquery:
		return p.subquery("EXISTS", x.Pattern, x.Where, x.Query)
	case *ast.CountSubquery:
		return p.subquery("COUNT", x.Pattern, x.Where, x.Query)
	case *ast.FunctionInvocation:
		return p.function(x)
	}
	p.fail(x)
	return xNull{}
}

func (p *scopeParser) subquery(kind string, pat *ast.Pattern, where *ast.Where, q ast.Query) scopeExpr {
	if pat != nil {
		return &xSub{kind: kind, body: []scopeClause{&cMatch{paths: p.paths(pat), where: p.where(where)}}}
	}
	if sq, ok := q.(*ast.SingleQuery); ok {
		body := p.query(sq)
		if r, ok := body[len(body)-1].(*cProj); ok && r.ret && !r.distinct && !r.aggregates() && r.limit < 0 && r.skip < 0 {
			body = body[:len(body)-1] // one row for each row before it
		}
		return &xSub{kind: kind, body: body}
	}
	p.fail(q)
	return xNull{}
}

func (p *scopeParser) function(x *ast.FunctionInvocation) scopeExpr {
	name := strings.ToLower(x.Name)
	switch name {
	case "any", "all", "none", "single":
		if c, ok := x.Args[0].(*ast.ListComprehension); ok {
			return &xQuant{kind: name, v: c.Variable, src: p.expr(c.Source), where: p.opt(c.Predicate)}
		}
	case "count", "sum", "min", "max", "collect", "avg", "stdev", "stdevp", "percentilecont", "percentiledisc":
		a := &xAgg{name: name, distinct: x.Distinct}
		if !x.CountStar {
			a.arg = p.expr(x.Args[0])
		}
		return a
	}
	return &xFn{name: name, args: p.exprs(x.Args)}
}

// parseScopeExpr reads one expression of the profile.
func parseScopeExpr(text string) (scopeExpr, error) {
	tree, err := parser.Parse("UNWIND " + text + " AS x RETURN x")
	if err != nil {
		return nil, err
	}
	p := &scopeParser{}
	q, ok := tree.(*ast.SingleQuery)
	if !ok {
		return nil, errScopeIll
	}
	cs := p.query(q)
	if p.err != nil {
		return nil, p.err
	}
	u, ok := cs[0].(*cUnwind)
	if !ok {
		return nil, errScopeIll
	}
	return u.x, nil
}
