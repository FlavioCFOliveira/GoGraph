package expr

// bind.go — variable references bound to row slots once per plan (rmp #3348).
//
// # What it removes
//
// The evaluator reads an [ast.Variable] through [RowContext.Get], which asks
// [RowLayout.Index] for the variable's slot on every row: a scan of the layout's
// names, or a hash probe past linearLayoutMax names. A filter outside the typed
// grammar pays it for every variable it names on every row; RowLayout.Index was
// 6.4 % of portal-base Q076's leaf samples before rmp #3343 took that filter off
// the boxed path, and Q055's OR filter still pays it.
//
// # The bound form
//
// The layout of a plan's rows is fixed once the plan is resolved, so the slot of
// every variable reference is known before the first row. [bindExpr] returns a
// copy of an expression in which each variable reference is a [*slotVar]: the
// original [*ast.Variable], embedded so the node still satisfies
// [ast.Expression] and prints as the variable, plus the layout and the slot it
// was bound against. Only the ancestors of a variable are copied; every other
// subtree is shared with the source, so a node the engine keys a memo on keeps
// its pointer unless a variable lies beneath it.
//
// The binder does not descend into a subquery, a pattern predicate or a pattern
// comprehension: those nodes are handed to the engine's [SubqueryEvaluator] and
// [PatternEvaluator], which evaluate their bodies against rows of their own, so
// they keep their pointers and their variables keep the name lookup.
//
// # Why the read is exact
//
// [slotVar.lookup] reads, against a context whose layout is the bound one, the
// overflow map first and then the slot — exactly the order [RowContext.Get]
// takes, with the slot [RowLayout.Index] would return. Against any other
// context (a different layout, a context with none) it calls Get. So the bound
// form needs no static scope analysis: a comprehension, quantifier or reduce
// variable that shadows a slot is in the overflow map ([RowContext.With]) and
// wins, as it does for Get, and a context the pattern evaluator derives with
// [RowContext.Clone] and [RowContext.Set] keeps the layout, so its slots are the
// ones Set wrote. A slot of -1 records a name the layout does not hold, which
// Get answers from the overflow map alone.
//
// # Concurrency
//
// A bound expression is immutable once [bindExpr] returns and safe for
// concurrent evaluation by any number of goroutines, like the AST it copies.

import (
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/exprseam"
)

func init() {
	exprseam.RegisterBind(bindExpr)
	exprseam.RegisterIndexProbe(setIndexProbe)
	exprseam.RegisterPartial(markPartialNode, markPartialRel)
}

// slotVar is a variable reference bound to slot of layout. It embeds the source
// variable, so it implements [ast.Expression] and prints as the variable.
type slotVar struct {
	*ast.Variable
	layout *RowLayout
	// slot is layout.Index(Name): -1 when the layout holds no such name.
	slot int
}

// lookup returns the value row binds to the variable, and whether it is bound,
// exactly as row.Get(v.Name) would (see the file comment).
func (v *slotVar) lookup(row RowContext) (Value, bool) {
	if row.layout != v.layout {
		return row.Get(v.Name)
	}
	if row.extra != nil {
		if x, ok := row.extra[v.Name]; ok {
			return x, true
		}
	}
	if v.slot >= 0 && v.slot < len(row.slots) {
		if x := row.slots[v.slot]; x != nil {
			return x, true
		}
	}
	return nil, false
}

// varName returns the name e references when e is a variable reference, bound
// or not.
func varName(e ast.Expression) (string, bool) {
	switch v := e.(type) {
	case *ast.Variable:
		return v.Name, true
	case *slotVar:
		return v.Name, true
	}
	return "", false
}

// varValue returns the value row binds to e when e is a variable reference,
// bound or not, with isVar true; an unbound variable yields nil. Any other e
// yields isVar false.
func varValue(e ast.Expression, row RowContext) (v Value, isVar bool) {
	switch n := e.(type) {
	case *ast.Variable:
		v, _ = row.Get(n.Name)
		return v, true
	case *slotVar:
		v, _ = n.lookup(row)
		return v, true
	}
	return nil, false
}

// bindExpr returns e with every variable reference bound to its slot in layout
// (see the file comment). e is not modified. A nil e or layout returns e.
func bindExpr(e ast.Expression, layout *RowLayout) ast.Expression {
	if e == nil || layout == nil {
		return e
	}
	out, _ := bindNode(e, layout)
	return out
}

// setIndexProbe makes every later [RowLayout.Index] call on l add 1 to c. It is
// registered with internal/exprseam for the tests that count name lookups.
func setIndexProbe(l *RowLayout, c *atomic.Int64) { l.probe = c }

// bindNode returns the bound form of e and whether it differs from e. A node
// kind the binder does not descend is returned as is.
func bindNode(e ast.Expression, l *RowLayout) (ast.Expression, bool) { // One case per descended node kind; splitting would obscure the mapping.
	switch n := e.(type) {
	case *ast.Variable:
		if n == nil {
			return e, false
		}
		return &slotVar{Variable: n, layout: l, slot: l.Index(n.Name)}, true
	case *ast.Property:
		r, ok := bindNode(n.Receiver, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Receiver = r
		return &cp, true
	case *ast.LabelPredicate:
		r, ok := bindNode(n.Receiver, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Receiver = r
		return &cp, true
	case *ast.BinaryOp:
		a, okA := bindNode(n.Left, l)
		b, okB := bindNode(n.Right, l)
		if !okA && !okB {
			return e, false
		}
		cp := *n
		cp.Left, cp.Right = a, b
		return &cp, true
	case *ast.UnaryOp:
		o, ok := bindNode(n.Operand, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Operand = o
		return &cp, true
	case *ast.FunctionInvocation:
		args, ok := bindList(n.Args, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Args = args
		return &cp, true
	case *ast.ListLiteral:
		elems, ok := bindList(n.Elements, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Elements = elems
		return &cp, true
	case *ast.MapLiteral:
		vals, ok := bindList(n.Values, l)
		if !ok {
			return e, false
		}
		cp := *n
		cp.Values = vals
		return &cp, true
	case *ast.SubscriptExpr:
		x, okX := bindNode(n.Expr, l)
		i, okI := bindNode(n.Index, l)
		if !okX && !okI {
			return e, false
		}
		cp := *n
		cp.Expr, cp.Index = x, i
		return &cp, true
	case *ast.SliceExpr:
		x, okX := bindNode(n.Expr, l)
		f, okF := bindNode(n.From, l)
		t, okT := bindNode(n.To, l)
		if !okX && !okF && !okT {
			return e, false
		}
		cp := *n
		cp.Expr, cp.From, cp.To = x, f, t
		return &cp, true
	case *ast.CaseExpression:
		return bindCase(n, l)
	case *ast.ListComprehension:
		s, okS := bindNode(n.Source, l)
		p, okP := bindNode(n.Predicate, l)
		q, okQ := bindNode(n.Projection, l)
		if !okS && !okP && !okQ {
			return e, false
		}
		cp := *n
		cp.Source, cp.Predicate, cp.Projection = s, p, q
		return &cp, true
	case *ast.ReduceExpr:
		i, okI := bindNode(n.Init, l)
		s, okS := bindNode(n.Source, l)
		p, okP := bindNode(n.Projection, l)
		if !okI && !okS && !okP {
			return e, false
		}
		cp := *n
		cp.Init, cp.Source, cp.Projection = i, s, p
		return &cp, true
	case *ast.MapProjection:
		return bindMapProjection(n, l)
	}
	return e, false
}

// bindList returns the bound form of es and whether any element differs. The
// source slice is never written: a changed list is a fresh slice.
func bindList(es []ast.Expression, l *RowLayout) ([]ast.Expression, bool) {
	var out []ast.Expression
	for i, x := range es {
		b, ok := bindNode(x, l)
		if !ok {
			continue
		}
		if out == nil {
			out = make([]ast.Expression, len(es))
			copy(out, es)
		}
		out[i] = b
	}
	if out == nil {
		return es, false
	}
	return out, true
}

// bindCase is [bindNode] for a CASE expression.
func bindCase(n *ast.CaseExpression, l *RowLayout) (ast.Expression, bool) {
	subj, okS := bindNode(n.Subject, l)
	els, okE := bindNode(n.ElseExpr, l)
	var alts []*ast.CaseAlternative
	for i, a := range n.Alternatives {
		c, okC := bindNode(a.Condition, l)
		q, okQ := bindNode(a.Consequent, l)
		if !okC && !okQ {
			continue
		}
		if alts == nil {
			alts = make([]*ast.CaseAlternative, len(n.Alternatives))
			copy(alts, n.Alternatives)
		}
		ca := *a
		ca.Condition, ca.Consequent = c, q
		alts[i] = &ca
	}
	if !okS && !okE && alts == nil {
		return n, false
	}
	cp := *n
	cp.Subject, cp.ElseExpr = subj, els
	if alts != nil {
		cp.Alternatives = alts
	}
	return &cp, true
}

// bindMapProjection is [bindNode] for a map projection. An item's key, when the
// item is a bare variable with no explicit key, is read back through [varName].
func bindMapProjection(n *ast.MapProjection, l *RowLayout) (ast.Expression, bool) {
	subj, okS := bindNode(n.Subject, l)
	var items []*ast.MapProjectionItem
	for i, it := range n.Items {
		v, ok := bindNode(it.Value, l)
		if !ok {
			continue
		}
		if items == nil {
			items = make([]*ast.MapProjectionItem, len(n.Items))
			copy(items, n.Items)
		}
		ci := *it
		ci.Value = v
		items[i] = &ci
	}
	if !okS && items == nil {
		return n, false
	}
	cp := *n
	cp.Subject = subj
	if items != nil {
		cp.Items = items
	}
	return &cp, true
}
