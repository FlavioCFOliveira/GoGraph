package ast

import (
	"iter"
	"reflect"
)

// Walk yields root and its descendant nodes in depth-first preorder. It visits
// UNION branches and list elements in order, including subquery bodies and
// expressions inside patterns. A shared subtree is visited at each occurrence, but for the
// WITH clauses of a parsed query: it holds them in its reading clauses and in its WITH list,
// and two visits at each level made the walk of nested subqueries exponential (rmp #4046).
// A nil root yields nothing. Breaking out of the
// loop stops the entire traversal.
func Walk(root Node) iter.Seq[Node] {
	return func(yield func(Node) bool) {
		w := walker{yield: yield}
		w.node(root)
	}
}

// WalkRow is [Walk] without the bodies of the EXISTS, COUNT and COLLECT subqueries: it yields
// such a subquery and nothing inside it. The clauses of a body have rows and groups of their
// own, so an aggregate in one, for example, is no aggregate of the expression root. A search
// that stops at a scope uses WalkRow, so that this is the only place that says where; one that
// asks about the bodies too uses Walk.
func WalkRow(root Node) iter.Seq[Node] {
	return func(yield func(Node) bool) {
		w := walker{yield: yield, row: true}
		w.node(root)
	}
}

// ReadsPartsOnly reports whether the value of a node of the kind of n depends on nothing but
// the values of its parts, if it is no variable, parameter or call itself. It is false for a
// pattern and a subquery, which read the graph and name variables without a [Variable], and for
// a kind it does not know. So a search that decides on a plan, and takes the safe answer where
// ReadsPartsOnly is false, is right for a kind of node added later.
func ReadsPartsOnly(n Node) bool {
	switch n.(type) {
	case *Variable, *Parameter, *FunctionInvocation,
		*Property, *LabelPredicate, *BinaryOp, *UnaryOp, *CaseExpression, *SubscriptExpr, *SliceExpr,
		*ListLiteral, *MapLiteral, *MapProjection, *ListComprehension, *ReduceExpr,
		*IntLiteral, *OverflowIntLit, *FloatLiteral, *StringLiteral, *BoolLiteral, *NullLiteral, *StarLiteral:
		return true
	}
	return false
}

// MapParts returns e with f(part) in place of each expression that is a direct part of it, in
// the order of [Walk]. e is not changed: the result is a copy, or e itself when f returned every
// part as it was. The parts of a pattern, a pattern comprehension and a subquery are not
// visited, because an expression cannot stand for the elements of a pattern.
func MapParts(e Expression, f func(Expression) Expression) Expression {
	changed := false
	part := func(p Expression) Expression {
		if p == nil {
			return nil
		}
		q := f(p)
		changed = changed || q != p
		return q
	}
	list := func(ps []Expression) []Expression {
		out := make([]Expression, len(ps))
		for i, p := range ps {
			out[i] = part(p)
		}
		return out
	}
	var out Expression
	switch n := e.(type) {
	case *Property:
		cp := *n
		cp.Receiver = part(n.Receiver)
		out = &cp
	case *LabelPredicate:
		cp := *n
		cp.Receiver = part(n.Receiver)
		out = &cp
	case *FunctionInvocation:
		cp := *n
		cp.Args = list(n.Args)
		out = &cp
	case *BinaryOp:
		cp := *n
		cp.Left, cp.Right = part(n.Left), part(n.Right)
		out = &cp
	case *UnaryOp:
		cp := *n
		cp.Operand = part(n.Operand)
		out = &cp
	case *CaseExpression:
		cp := *n
		cp.Subject = part(n.Subject)
		cp.Alternatives = make([]*CaseAlternative, len(n.Alternatives))
		for i, alt := range n.Alternatives {
			if alt != nil {
				a := *alt
				a.Condition, a.Consequent = part(alt.Condition), part(alt.Consequent)
				cp.Alternatives[i] = &a
			}
		}
		cp.ElseExpr = part(n.ElseExpr)
		out = &cp
	case *ListLiteral:
		cp := *n
		cp.Elements = list(n.Elements)
		out = &cp
	case *MapLiteral:
		cp := *n
		cp.Values = list(n.Values)
		out = &cp
	case *MapProjection:
		cp := *n
		cp.Subject = part(n.Subject)
		cp.Items = make([]*MapProjectionItem, len(n.Items))
		for i, item := range n.Items {
			if item != nil {
				it := *item
				it.Value = part(item.Value)
				cp.Items[i] = &it
			}
		}
		out = &cp
	case *SubscriptExpr:
		cp := *n
		cp.Expr, cp.Index = part(n.Expr), part(n.Index)
		out = &cp
	case *SliceExpr:
		cp := *n
		cp.Expr, cp.From, cp.To = part(n.Expr), part(n.From), part(n.To)
		out = &cp
	case *ListComprehension:
		cp := *n
		cp.Source, cp.Predicate, cp.Projection = part(n.Source), part(n.Predicate), part(n.Projection)
		out = &cp
	case *ReduceExpr:
		cp := *n
		cp.Init, cp.Source, cp.Projection = part(n.Init), part(n.Source), part(n.Projection)
		out = &cp
	}
	if !changed {
		return e
	}
	return out
}

// WalkScopes calls enter for the nodes [Walk] yields, in its order, and leave for each of
// them after its descendants. A false from enter stops the traversal; leave is then not
// called for the nodes still open.
func WalkScopes(root Node, enter func(Node) bool, leave func(Node)) {
	w := walker{yield: enter, leave: leave}
	w.node(root)
}

// walker visits the nodes of a tree. It recurses once per level of the tree, and
// stops below maxDepth when that is positive.
type walker struct {
	yield    func(Node) bool
	leave    func(Node) // or nil
	depth    int        // the levels above the node visited
	row      bool       // do not enter subqueries ([WalkRow])
	maxDepth int
	tooDeep  bool // the walk ended at maxDepth
}

func (w *walker) node(node Node) bool {
	// Optional concrete children (for example Match.Where) become typed nil
	// pointers when passed as Node. All implementations of Node are pointers.
	if node == nil || reflect.ValueOf(node).IsNil() {
		return true
	}
	if w.maxDepth > 0 && w.depth >= w.maxDepth {
		w.tooDeep = true
		return false
	}
	w.depth++
	more := w.yield(node) && w.children(node)
	w.depth--
	if more && w.leave != nil {
		w.leave(node)
	}
	return more
}

func (w *walker) children(node Node) bool {
	switch n := node.(type) {
	case *MultiQuery:
		return walkNodes(w, n.Parts)
	case *SingleQuery:
		return walkNodes(w, n.ReadingClauses) && walkNodes(w, n.OtherWith()) && walkNodes(w, n.UpdatingClauses) && w.node(n.Return)
	case *Union:
		return w.node(n.Query)
	case *Match:
		return w.node(n.Pattern) && w.node(n.Where)
	case *OptionalMatch:
		return w.node(n.Pattern) && w.node(n.Where)
	case *Where:
		return w.node(n.Predicate)
	case *Unwind:
		return w.node(n.Expr)
	case *Return:
		return w.projection(n.Projection)
	case *With:
		return w.projection(n.Projection) && w.node(n.Where)
	case *Call:
		return walkNodes(w, n.Args) && w.node(n.Where)
	case *CallSubquery:
		return w.node(n.Query) && w.node(n.BatchSize)
	case *Create:
		return w.node(n.Pattern)
	case *Merge:
		return w.node(n.Pattern) && w.setItems(n.OnCreate) && w.setItems(n.OnMatch)
	case *Set:
		return w.setItems(n.Items)
	case *Remove:
		for _, item := range n.Items {
			if item != nil && !w.node(item.Target) {
				return false
			}
		}
	case *Delete:
		return walkNodes(w, n.Expressions)
	case *DetachDelete:
		return walkNodes(w, n.Expressions)
	case *Foreach:
		return w.node(n.Expr) && walkNodes(w, n.Body)
	case *Pattern:
		return walkNodes(w, n.Paths)
	case *PathPattern:
		for step := n.Head; step != nil; step = step.Next {
			if !w.node(step.Relationship) || !w.node(step.Node) {
				return false
			}
		}
	case *NodePattern:
		return w.node(n.Properties)
	case *RelationshipPattern:
		return w.node(n.Properties)
	case Expression:
		return w.expression(n)
	}
	return true
}

func walkNodes[T Node](w *walker, nodes []T) bool {
	for _, n := range nodes {
		if !w.node(n) {
			return false
		}
	}
	return true
}

func (w *walker) projection(p *Projection) bool {
	if p == nil {
		return true
	}
	for _, item := range p.Items {
		if item != nil && !w.node(item.Expr) {
			return false
		}
	}
	for _, item := range p.OrderBy {
		if item != nil && !w.node(item.Expr) {
			return false
		}
	}
	return w.node(p.Skip) && w.node(p.Limit)
}

func (w *walker) setItems(items []*SetItem) bool {
	for _, item := range items {
		if item != nil && (!w.node(item.Target) || !w.node(item.Value)) {
			return false
		}
	}
	return true
}

func (w *walker) expression(expr Expression) bool {
	switch n := expr.(type) {
	case *Property:
		return w.node(n.Receiver)
	case *FunctionInvocation:
		return walkNodes(w, n.Args)
	case *BinaryOp:
		return w.node(n.Left) && w.node(n.Right)
	case *UnaryOp:
		return w.node(n.Operand)
	case *LabelPredicate:
		return w.node(n.Receiver)
	case *CaseExpression:
		if !w.node(n.Subject) {
			return false
		}
		for _, alt := range n.Alternatives {
			if alt != nil && (!w.node(alt.Condition) || !w.node(alt.Consequent)) {
				return false
			}
		}
		return w.node(n.ElseExpr)
	case *ListLiteral:
		return walkNodes(w, n.Elements)
	case *MapLiteral:
		return walkNodes(w, n.Values)
	case *ListComprehension:
		return w.node(n.Source) && w.node(n.Predicate) && w.node(n.Projection)
	case *PatternComprehension:
		return w.node(n.Pattern) && w.node(n.Predicate) && w.node(n.Projection)
	case *MapProjection:
		if !w.node(n.Subject) {
			return false
		}
		for _, item := range n.Items {
			if item != nil && !w.node(item.Value) {
				return false
			}
		}
	case *ExistsSubquery:
		return w.row || w.node(n.Pattern) && w.node(n.Where) && w.node(n.Query)
	case *CountSubquery:
		return w.row || w.node(n.Pattern) && w.node(n.Where) && w.node(n.Query)
	case *CollectSubquery:
		return w.row || w.node(n.Query)
	case *SubscriptExpr:
		return w.node(n.Expr) && w.node(n.Index)
	case *SliceExpr:
		return w.node(n.Expr) && w.node(n.From) && w.node(n.To)
	case *ReduceExpr:
		return w.node(n.Init) && w.node(n.Source) && w.node(n.Projection)
	}
	return true
}
