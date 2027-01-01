package ast

import (
	"strings"
)

// ----------------------------------------------------------------------------
// Expression nodes
// All types in this file implement Expression (and therefore Node).
// ----------------------------------------------------------------------------

// Variable is a named reference: n, r, x.
type Variable struct {
	Name   string
	Pos    Position
	EndPos Position
}

func (*Variable) astNode()  {}
func (*Variable) exprNode() {}

// String returns the variable name.
func (v *Variable) String() string { return v.Name }

// Parameter is a query parameter: $name or $0.
type Parameter struct {
	Name   string // the name/index without the leading '$'
	Pos    Position
	EndPos Position
}

func (*Parameter) astNode()  {}
func (*Parameter) exprNode() {}

// String returns the Cypher parameter reference.
func (p *Parameter) String() string { return "$" + p.Name }

// Property is a property access: expr.key.
type Property struct {
	Receiver Expression
	Key      string
	Pos      Position
	EndPos   Position
}

func (*Property) astNode()  {}
func (*Property) exprNode() {}

// String returns the Cypher property access.
func (p *Property) String() string { return chainString(p) }

// FunctionInvocation is a function call: func(args…) or func(DISTINCT args…).
type FunctionInvocation struct {
	Name      string
	Namespace []string // e.g. ["apoc", "path"] for apoc.path.expand
	Args      []Expression
	Pos       Position
	EndPos    Position
	Distinct  bool
	// CountStar is true when this is COUNT(*). String() renders it as
	// "count(*)" and downstream aggregation detects it without needing
	// a wildcard argument expression.
	CountStar bool
	// Quantifier is true for `all(x IN list WHERE …)`, or the same with any, none or
	// single: a form of the language, not a call. Its one argument is a
	// [ListComprehension] without a projection.
	Quantifier bool
	// Volatile is true for a call whose function may give another value, or have
	// an effect, each time: a function of the host that its registry does not
	// declare pure. The engine sets it before the statement is planned; no pass
	// may repeat such a call, or move it to where it runs another number of times.
	Volatile bool
	// Host is true for a call of a function the host's registry supplies, whatever
	// its name: `size(x)` is not the openCypher function when the registry replaces
	// size. The engine sets it with Volatile.
	Host bool
	// Internal is true for a call the planner itself writes: it calls the built-in
	// function, whatever the host's registry gives for the name.
	Internal bool
}

func (*FunctionInvocation) astNode()  {}
func (*FunctionInvocation) exprNode() {}

// Builtin returns the lower-cased name of the openCypher function f calls, or "" when f
// calls a function of the host or one in a namespace. Whatever gives a call a meaning by
// its name asks this, never Name (rmp #3883).
func (f *FunctionInvocation) Builtin() string {
	if f.Host || len(f.Namespace) != 0 {
		return ""
	}
	return strings.ToLower(f.Name)
}

// String returns the Cypher function call.
func (f *FunctionInvocation) String() string {
	parts := make([]string, 0, len(f.Namespace)+1)
	parts = append(parts, f.Namespace...)
	parts = append(parts, f.Name)
	funcName := strings.Join(parts, ".")

	if f.CountStar {
		return funcName + "(*)"
	}

	argParts := make([]string, len(f.Args))
	for i, a := range f.Args {
		argParts[i] = a.String()
	}
	argStr := strings.Join(argParts, ", ")
	switch {
	case f.Quantifier:
		argStr = strings.TrimSuffix(strings.TrimPrefix(argStr, "["), "]")
	case argStr == "*":
		argStr = "`*`" // the variable of that name: count(`*`) is not count(*)
	}

	if f.Distinct {
		return funcName + "(DISTINCT " + argStr + ")"
	}
	return funcName + "(" + argStr + ")"
}

// BinaryOp is a binary operator expression: left OP right.
type BinaryOp struct {
	Left     Expression
	Right    Expression
	Operator string // e.g. "+", "-", "=", "<>", "AND", "OR", "IN", "CONTAINS"
	Pos      Position
	EndPos   Position
	// Parenthesized records that the source had parentheses around this operator.
	// The parser sets it only on IN, CONTAINS, STARTS WITH and ENDS WITH. It records
	// how the source was written, like Pos, and has no meaning of its own: two
	// trees that differ only in it are the same expression, and [Print], which
	// writes every parenthesis, yields a text whose tree has it set.
	Parenthesized bool
}

func (*BinaryOp) astNode()  {}
func (*BinaryOp) exprNode() {}

// String returns the Cypher infix expression.
func (b *BinaryOp) String() string { return chainString(b) }

// UnaryOp is a unary operator expression: OP expr.
type UnaryOp struct {
	Operand  Expression
	Operator string // e.g. "-", "NOT", "IS NULL", "IS NOT NULL"
	Pos      Position
	EndPos   Position
}

func (*UnaryOp) astNode()  {}
func (*UnaryOp) exprNode() {}

// String returns the Cypher prefix expression.
func (u *UnaryOp) String() string { return chainString(u) }

// LabelPredicate is the conjunctive-label test on a node-valued
// expression: `n:Foo:Bar` evaluates to true when n is a node carrying
// every named label. The form appears both in WHERE filters and as a
// stand-alone projection (`RETURN (n:Foo)`). Receiver may be any
// expression; at evaluation time non-Node values yield NULL.
type LabelPredicate struct {
	Receiver Expression
	Labels   []string
	Pos      Position
	EndPos   Position
}

func (*LabelPredicate) astNode()  {}
func (*LabelPredicate) exprNode() {}

// String returns the Cypher predicate `(receiver:Label1:Label2)`. The
// parentheses match the canonical openCypher column-header form
// projected by `RETURN (n:Foo)`, so RETURN columns line up with the
// TCK comparison table.
func (l *LabelPredicate) String() string {
	var b strings.Builder
	b.WriteByte('(')
	b.WriteString(l.Receiver.String())
	for _, lbl := range l.Labels {
		b.WriteByte(':')
		b.WriteString(lbl)
	}
	b.WriteByte(')')
	return b.String()
}

// CaseAlternative is a single WHEN … THEN … arm in a CASE expression.
type CaseAlternative struct {
	Condition  Expression
	Consequent Expression
	Pos        Position
	EndPos     Position
}

// String returns the WHEN…THEN arm.
func (c *CaseAlternative) String() string {
	return "WHEN " + c.Condition.String() + " THEN " + c.Consequent.String()
}

// CaseExpression is a CASE expression, either generic or value-form.
//
//	CASE [subject] WHEN … THEN … [ELSE …] END
type CaseExpression struct {
	Subject      Expression // nil for generic CASE
	ElseExpr     Expression // nil when no ELSE clause
	Alternatives []*CaseAlternative
	Pos          Position
	EndPos       Position
}

func (*CaseExpression) astNode()  {}
func (*CaseExpression) exprNode() {}

// String returns the Cypher CASE expression.
func (c *CaseExpression) String() string {
	var b strings.Builder
	b.WriteString("CASE")
	if c.Subject != nil {
		b.WriteString(" " + c.Subject.String())
	}
	for _, alt := range c.Alternatives {
		b.WriteString(" " + alt.String())
	}
	if c.ElseExpr != nil {
		b.WriteString(" ELSE " + c.ElseExpr.String())
	}
	b.WriteString(" END")
	return b.String()
}

// ListComprehension is a list comprehension: [var IN list WHERE pred | expr].
type ListComprehension struct {
	Source     Expression
	Predicate  Expression // nil when no WHERE clause
	Projection Expression // nil when no projection expression
	Variable   string
	Pos        Position
	EndPos     Position
}

func (*ListComprehension) astNode()  {}
func (*ListComprehension) exprNode() {}

// String returns the Cypher list comprehension.
func (l *ListComprehension) String() string {
	out := "[" + l.Variable + " IN " + l.Source.String()
	if l.Predicate != nil {
		out += " WHERE " + l.Predicate.String()
	}
	if l.Projection != nil {
		out += " | " + l.Projection.String()
	}
	out += "]"
	return out
}

// PatternComprehension is a pattern comprehension:
// [(a)-[r]->(b) WHERE pred | expr].
type PatternComprehension struct {
	Predicate  Expression // nil when no WHERE clause
	Projection Expression
	Variable   *string // optional path variable
	Pattern    *PathPattern
	Pos        Position
	EndPos     Position
}

func (*PatternComprehension) astNode()  {}
func (*PatternComprehension) exprNode() {}

// String returns the Cypher pattern comprehension.
func (p *PatternComprehension) String() string {
	out := "["
	if p.Variable != nil {
		out += *p.Variable + " = "
	}
	out += p.Pattern.String()
	if p.Predicate != nil {
		out += " WHERE " + p.Predicate.String()
	}
	out += " | " + p.Projection.String() + "]"
	return out
}

// MapProjectionItem represents one item in a map projection.
type MapProjectionItem struct {
	Value  Expression // nil for the property-selector shorthand (`.key`)
	Key    string     // explicit key when present; otherwise empty
	Pos    Position
	EndPos Position
	IsAll  bool // true for the .*  selector
}

// String returns the item representation.
func (m *MapProjectionItem) String() string {
	if m.IsAll {
		return ".*"
	}
	if m.Value == nil {
		// property selector: `.key`
		return "." + m.Key
	}
	if m.Key != "" {
		return m.Key + ": " + m.Value.String()
	}
	return m.Value.String()
}

// MapProjection is a map projection expression: n {.name, .age, extra: $x}.
//
// The map-projection production lives in the ANTLR grammar
// (cypher/parser/grammar/CypherParser.g4, the mapProjection / mapProjectionItem
// rules); the parser visitor
// ([github.com/FlavioCFOliveira/GoGraph/cypher/parser] VisitMapProjection)
// constructs this node, which is then evaluated by
// ([github.com/FlavioCFOliveira/GoGraph/cypher/expr] evalMapProjection) and
// type-checked by the semantic analyser. Map projection is an accepted
// openCypher extension (CIP2014-12-12); it is NOT part of the openCypher TCK,
// so it does not affect TCK conformance.
type MapProjection struct {
	Subject Expression
	Items   []*MapProjectionItem
	Pos     Position
	EndPos  Position
}

func (*MapProjection) astNode()  {}
func (*MapProjection) exprNode() {}

// String returns the Cypher map projection.
func (m *MapProjection) String() string {
	parts := make([]string, len(m.Items))
	for i, item := range m.Items {
		parts[i] = item.String()
	}
	return m.Subject.String() + " {" + strings.Join(parts, ", ") + "}"
}

// ExistsSubquery is an EXISTS { … } subquery expression.
type ExistsSubquery struct {
	Pattern *Pattern // pattern form: EXISTS { (a)-[r]->(b) }
	Where   *Where   // optional inline WHERE clause for the pattern form
	// Query is the full subquery form: EXISTS { MATCH … RETURN … }. It holds a
	// *SingleQuery for a one-branch body and a *MultiQuery for a UNION body
	// (EXISTS { … RETURN … UNION … RETURN … }); it is nil for the pattern form.
	// [QueryBranches] enumerates the branches of either shape.
	Query  Query
	Pos    Position
	EndPos Position
	// Call records that the source is the function call exists(pattern): Pattern
	// holds that one path, without Where, and it introduces no variable.
	Call bool
}

func (*ExistsSubquery) astNode()  {}
func (*ExistsSubquery) exprNode() {}

// String returns the Cypher EXISTS subquery.
func (e *ExistsSubquery) String() string {
	if e.Call {
		return "exists(" + e.Pattern.String() + ")"
	}
	if e.Pattern != nil {
		out := "EXISTS { " + e.Pattern.String()
		if e.Where != nil {
			out += " " + e.Where.String()
		}
		return out + " }"
	}
	return "EXISTS { " + e.Query.String() + " }"
}

// CountSubquery is a COUNT { … } subquery expression.
type CountSubquery struct {
	Pattern *Pattern // pattern form: COUNT { (a)-[r]->(b) }
	Where   *Where   // optional inline WHERE clause for the pattern form
	// Query is the full subquery form: COUNT { MATCH … RETURN … }. It holds a
	// *SingleQuery for a one-branch body and a *MultiQuery for a UNION body; it
	// is nil for the pattern form. [QueryBranches] enumerates the branches of
	// either shape.
	Query  Query
	Pos    Position
	EndPos Position
}

func (*CountSubquery) astNode()  {}
func (*CountSubquery) exprNode() {}

// String returns the Cypher COUNT subquery.
func (c *CountSubquery) String() string {
	if c.Pattern != nil {
		out := "COUNT { " + c.Pattern.String()
		if c.Where != nil {
			out += " " + c.Where.String()
		}
		return out + " }"
	}
	return "COUNT { " + c.Query.String() + " }"
}

// CollectSubquery is a COLLECT { … } subquery expression (rmp #2047). It
// evaluates to a list holding the single column its body returns, one element
// per row the body produces, in the body's row order. Unlike the collect()
// aggregate it keeps null elements, and an empty body yields an empty list.
//
// The body always has the block form: Neo4j makes the trailing RETURN of a
// COLLECT subquery mandatory and requires it to return exactly one column, so
// there is no pattern form.
type CollectSubquery struct {
	// Query is the body: a *SingleQuery for a one-branch body and a *MultiQuery
	// for a UNION body. [QueryBranches] enumerates the branches of either shape.
	Query  Query
	Pos    Position
	EndPos Position
}

func (*CollectSubquery) astNode()  {}
func (*CollectSubquery) exprNode() {}

// String returns the Cypher COLLECT subquery.
func (c *CollectSubquery) String() string {
	return "COLLECT { " + c.Query.String() + " }"
}

// SubscriptExpr is a subscript access: expr[index].
type SubscriptExpr struct {
	Expr   Expression
	Index  Expression
	Pos    Position
	EndPos Position
}

func (*SubscriptExpr) astNode()  {}
func (*SubscriptExpr) exprNode() {}

// String returns the Cypher subscript expression.
func (s *SubscriptExpr) String() string { return chainString(s) }

// SliceExpr is a slice expression: expr[from..to].
type SliceExpr struct {
	Expr   Expression
	From   Expression // nil when absent
	To     Expression // nil when absent
	Pos    Position
	EndPos Position
}

func (*SliceExpr) astNode()  {}
func (*SliceExpr) exprNode() {}

// String returns the Cypher slice expression.
func (s *SliceExpr) String() string { return chainString(s) }

// ReduceExpr is a reduce expression: reduce(acc = init, x IN list | expr).
// AccVar is the accumulator variable name, Init is the initial value expression,
// ElemVar is the loop variable name, Source is the list expression, and
// Projection is the accumulation expression evaluated on each iteration.
type ReduceExpr struct {
	Init       Expression
	Source     Expression
	Projection Expression
	AccVar     string
	ElemVar    string
	Pos        Position
	EndPos     Position
}

func (*ReduceExpr) astNode()  {}
func (*ReduceExpr) exprNode() {}

// String returns the Cypher reduce expression.
func (r *ReduceExpr) String() string {
	return "reduce(" + r.AccVar + " = " + r.Init.String() +
		", " + r.ElemVar + " IN " + r.Source.String() +
		" | " + r.Projection.String() + ")"
}

// chainString renders the operators that nest to the left without a bracket in the
// source, so a statement can chain hundreds of thousands of them: it writes into one
// buffer, where concatenating the operands would copy the text once per level.
func chainString(e Expression) string {
	var b strings.Builder
	writeChain(&b, e)
	return b.String()
}

func writeChain(b *strings.Builder, e Expression) {
	switch n := e.(type) {
	case *Property:
		writeChain(b, n.Receiver)
		b.WriteByte('.')
		b.WriteString(n.Key)
	case *BinaryOp:
		b.WriteByte('(')
		writeChain(b, n.Left)
		b.WriteByte(' ')
		b.WriteString(n.Operator)
		b.WriteByte(' ')
		writeChain(b, n.Right)
		b.WriteByte(')')
	case *UnaryOp:
		b.WriteByte('(')
		switch n.Operator {
		case "IS NULL", "IS NOT NULL": // postfix in Cypher
			writeChain(b, n.Operand)
			b.WriteByte(' ')
			b.WriteString(n.Operator)
		default:
			b.WriteString(n.Operator)
			b.WriteByte(' ')
			writeChain(b, n.Operand)
		}
		b.WriteByte(')')
	case *SubscriptExpr:
		writeChain(b, n.Expr)
		b.WriteByte('[')
		writeChain(b, n.Index)
		b.WriteByte(']')
	case *SliceExpr:
		writeChain(b, n.Expr)
		b.WriteByte('[')
		if n.From != nil {
			writeChain(b, n.From)
		}
		b.WriteString("..")
		if n.To != nil {
			writeChain(b, n.To)
		}
		b.WriteByte(']')
	default:
		b.WriteString(e.String())
	}
}
