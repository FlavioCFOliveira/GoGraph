package ast

import (
	"math"
	"strings"
	"unicode/utf8"
)

// Print returns the canonical Cypher representation of q.
//
// The output is deterministic and differs from q.String() in one critical
// respect: string literals are emitted with double-quotes ("value") rather
// than single-quotes ('value').  This is required for the round-trip property
// (see package-level documentation): the grammar's CHAR_LITERAL rule matches
// only a single character in single-quotes, so multi-character values enclosed
// in single-quotes are lexed as identifiers rather than string literals.
// Double-quoted STRING_LITERAL has no such restriction.
//
// It also differs from String() in how it writes names. Every name in an
// identifier position — variables, labels, relationship types, property and map
// keys, aliases, parameters, function and procedure names — that is not a valid
// unescaped symbolic name is written backtick-quoted, with each backtick inside
// it doubled, per openCypher's EscapedSymbolicName. That covers the empty name, a
// name containing any character outside the identifier set, a name starting with
// a digit, and a name the lexer reads as a keyword (rmp #3178).
//
// All other formatting rules are inherited from the existing String() methods:
//   - Keywords in UPPER CASE
//   - Single-space token separators
//   - Explicit parentheses around every binary and unary operator
//
// Round-trip guarantee: for any Cypher query Q that [github.com/FlavioCFOliveira/GoGraph/cypher/parser.Parse]
// accepts, Parse(Print(Parse(Q))) produces an AST that is structurally equal to
// Parse(Q) when Position fields are ignored.
func Print(q Query) string {
	var p printer
	return p.query(q)
}

// printer holds no mutable state; all methods are value receivers.
// It is a zero-allocation, call-stack-only traversal.
type printer struct{}

// ─────────────────────────────────────────────────────────────────────────────
// Query-level
// ─────────────────────────────────────────────────────────────────────────────

func (p printer) query(q Query) string {
	switch v := q.(type) {
	case *SingleQuery:
		return p.singleQuery(v)
	case *MultiQuery:
		return p.multiQuery(v)
	default:
		// Fallback: use the node's own String() method.
		return q.String()
	}
}

func (p printer) singleQuery(q *SingleQuery) string {
	parts := make([]string, 0, len(q.ReadingClauses)+len(q.With)+len(q.UpdatingClauses)+1)
	for _, rc := range q.ReadingClauses {
		parts = append(parts, p.readingClause(rc))
	}
	// When LeadingCountSet is true (parser-generated MultiPartQ queries), WITH
	// clauses are already embedded in ReadingClauses in document order — skip
	// q.With to avoid printing them twice.
	for _, w := range q.OtherWith() {
		parts = append(parts, p.withClause(w))
	}
	for _, uc := range q.UpdatingClauses {
		parts = append(parts, p.updatingClause(uc))
	}
	if q.Return != nil {
		parts = append(parts, p.returnClause(q.Return))
	}
	return strings.Join(parts, " ")
}

func (p printer) multiQuery(q *MultiQuery) string {
	if len(q.Parts) == 0 {
		return ""
	}
	keyword := " UNION "
	if q.All {
		keyword = " UNION ALL "
	}
	parts := make([]string, len(q.Parts))
	for i, part := range q.Parts {
		parts[i] = p.singleQuery(part)
	}
	return strings.Join(parts, keyword)
}

// ─────────────────────────────────────────────────────────────────────────────
// Clauses
// ─────────────────────────────────────────────────────────────────────────────

func (p printer) readingClause(rc ReadingClause) string {
	switch v := rc.(type) {
	case *Match:
		return p.matchClause(v)
	case *OptionalMatch:
		return p.optionalMatchClause(v)
	case *Unwind:
		return p.unwindClause(v)
	case *Return:
		return p.returnClause(v)
	case *With:
		return p.withClause(v)
	case *Call:
		return p.callClause(v)
	case *CallSubquery:
		out := "CALL { " + p.query(v.Query) + " }"
		if v.InTransactions {
			out += " IN TRANSACTIONS"
			if v.BatchSize != nil {
				out += " OF " + p.expr(v.BatchSize) + " ROWS"
			}
		}
		return out
	case *Where:
		return p.whereClause(v)
	default:
		return rc.String()
	}
}

func (p printer) updatingClause(uc UpdatingClause) string {
	switch v := uc.(type) {
	case *Create:
		return p.createClause(v)
	case *Merge:
		return p.mergeClause(v)
	case *Set:
		return p.setClause(v)
	case *Remove:
		return p.removeClause(v)
	case *Delete:
		return p.deleteClause(v)
	case *DetachDelete:
		return p.detachDeleteClause(v)
	case *Call:
		return p.callClause(v)
	case *Foreach:
		return p.foreachClause(v)
	default:
		return uc.String()
	}
}

func (p printer) matchClause(m *Match) string {
	out := "MATCH " + p.pattern(m.Pattern) + hintsString(m.Hints)
	if m.Where != nil {
		out += " " + p.whereClause(m.Where)
	}
	return out
}

func (p printer) optionalMatchClause(o *OptionalMatch) string {
	out := "OPTIONAL MATCH " + p.pattern(o.Pattern) + hintsString(o.Hints)
	if o.Where != nil {
		out += " " + p.whereClause(o.Where)
	}
	return out
}

func (p printer) whereClause(w *Where) string {
	return "WHERE " + p.expr(w.Predicate)
}

func (p printer) unwindClause(u *Unwind) string {
	return "UNWIND " + p.expr(u.Expr) + " AS " + quoteName(u.Variable)
}

func (p printer) returnClause(r *Return) string {
	return "RETURN " + p.projection(r.Projection)
}

func (p printer) withClause(w *With) string {
	out := "WITH " + p.projection(w.Projection)
	if w.Where != nil {
		out += " " + p.whereClause(w.Where)
	}
	return out
}

func (p printer) foreachClause(f *Foreach) string {
	parts := make([]string, len(f.Body))
	for i, c := range f.Body {
		parts[i] = p.updatingClause(c)
	}
	return "FOREACH (" + quoteName(f.Var) + " IN " + p.expr(f.Expr) + " | " + strings.Join(parts, " ") + ")"
}

func (p printer) createClause(c *Create) string {
	return "CREATE " + p.pattern(c.Pattern)
}

func (p printer) mergeClause(m *Merge) string {
	out := "MERGE " + p.pathPattern(m.Pattern)
	if len(m.OnCreate) > 0 {
		parts := make([]string, len(m.OnCreate))
		for i, s := range m.OnCreate {
			parts[i] = p.setItem(s)
		}
		out += " ON CREATE SET " + strings.Join(parts, ", ")
	}
	if len(m.OnMatch) > 0 {
		parts := make([]string, len(m.OnMatch))
		for i, s := range m.OnMatch {
			parts[i] = p.setItem(s)
		}
		out += " ON MATCH SET " + strings.Join(parts, ", ")
	}
	return out
}

func (p printer) setClause(s *Set) string {
	parts := make([]string, len(s.Items))
	for i, item := range s.Items {
		parts[i] = p.setItem(item)
	}
	return "SET " + strings.Join(parts, ", ")
}

func (p printer) setItem(s *SetItem) string {
	if len(s.Labels) > 0 {
		out := p.expr(s.Target)
		for _, l := range s.Labels {
			out += ":" + quoteName(l)
		}
		return out
	}
	return p.expr(s.Target) + " " + s.Operator + " " + p.expr(s.Value)
}

func (p printer) removeClause(r *Remove) string {
	parts := make([]string, len(r.Items))
	for i, item := range r.Items {
		parts[i] = p.removeItem(item)
	}
	return "REMOVE " + strings.Join(parts, ", ")
}

func (p printer) removeItem(r *RemoveItem) string {
	if len(r.Labels) > 0 {
		out := p.expr(r.Target)
		for _, l := range r.Labels {
			out += ":" + quoteName(l)
		}
		return out
	}
	return p.expr(r.Target)
}

func (p printer) deleteClause(d *Delete) string {
	parts := make([]string, len(d.Expressions))
	for i, e := range d.Expressions {
		parts[i] = p.expr(e)
	}
	return "DELETE " + strings.Join(parts, ", ")
}

func (p printer) detachDeleteClause(d *DetachDelete) string {
	parts := make([]string, len(d.Expressions))
	for i, e := range d.Expressions {
		parts[i] = p.expr(e)
	}
	return "DETACH DELETE " + strings.Join(parts, ", ")
}

func (p printer) callClause(c *Call) string {
	out := "CALL " + p.qualifiedName(c.Namespace, c.Procedure)

	// The argument list is always written, "()" when empty: the parser yields a
	// nil Args for both "CALL p" and "CALL p()", and openCypher's in-query CALL
	// (ExplicitProcedureInvocation) requires the parentheses (rmp #3178).
	argParts := make([]string, len(c.Args))
	for i, a := range c.Args {
		argParts[i] = p.expr(a)
	}
	out += "(" + strings.Join(argParts, ", ") + ")"

	if c.Yield != nil {
		if len(c.Yield) == 0 {
			out += " YIELD *"
		} else {
			yieldParts := make([]string, len(c.Yield))
			for i, y := range c.Yield {
				yieldParts[i] = p.yieldItem(y)
			}
			out += " YIELD " + strings.Join(yieldParts, ", ")
		}
	}

	if c.Where != nil {
		out += " " + p.whereClause(c.Where)
	}
	return out
}

func (p printer) yieldItem(y *YieldItem) string {
	if y.Alias != nil {
		return quoteName(y.Name) + " AS " + quoteName(*y.Alias)
	}
	return quoteName(y.Name)
}

// qualifiedName writes a function or procedure name, each dot-separated part
// quoted on its own: the grammar's invocationName is symbol (DOT symbol)*.
func (p printer) qualifiedName(namespace []string, name string) string {
	parts := make([]string, 0, len(namespace)+1)
	for _, ns := range namespace {
		parts = append(parts, quoteName(ns))
	}
	parts = append(parts, quoteName(name))
	return strings.Join(parts, ".")
}

// ─────────────────────────────────────────────────────────────────────────────
// Projection
// ─────────────────────────────────────────────────────────────────────────────

func (p printer) projection(proj *Projection) string {
	out := ""
	if proj.Distinct {
		out += "DISTINCT "
	}
	if proj.All {
		out += "*"
	}
	for i, item := range proj.Items {
		if i > 0 || proj.All {
			out += ", "
		}
		out += p.projectionItem(item)
	}
	if len(proj.OrderBy) > 0 {
		out += " ORDER BY "
		for i, s := range proj.OrderBy {
			if i > 0 {
				out += ", "
			}
			out += p.sortItem(s)
		}
	}
	if proj.Skip != nil {
		out += " SKIP " + p.expr(proj.Skip)
	}
	if proj.Limit != nil {
		out += " LIMIT " + p.expr(proj.Limit)
	}
	return out
}

func (p printer) projectionItem(item *ProjectionItem) string {
	if item.Alias != nil {
		return p.expr(item.Expr) + " AS " + quoteName(*item.Alias)
	}
	return p.expr(item.Expr)
}

func (p printer) sortItem(s *SortItem) string {
	if s.Descending {
		return p.expr(s.Expr) + " DESC"
	}
	return p.expr(s.Expr) + " ASC"
}

// ─────────────────────────────────────────────────────────────────────────────
// Patterns
// ─────────────────────────────────────────────────────────────────────────────

func (p printer) pattern(pat *Pattern) string {
	parts := make([]string, len(pat.Paths))
	for i, path := range pat.Paths {
		parts[i] = p.pathPattern(path)
	}
	return strings.Join(parts, ", ")
}

func (p printer) pathPattern(pp *PathPattern) string {
	out := ""
	if pp.Variable != nil {
		out += quoteName(*pp.Variable) + " = "
	}
	end := ""
	switch pp.Shortest {
	case ShortestSingle:
		out, end = out+"shortestPath(", ")"
	case ShortestAll:
		out, end = out+"allShortestPaths(", ")"
	}
	el := pp.Head
	for el != nil {
		if el.Relationship != nil {
			out += p.relationshipPattern(el.Relationship)
		}
		if el.Node != nil {
			out += p.nodePattern(el.Node)
		}
		el = el.Next
	}
	return out + end
}

func (p printer) nodePattern(n *NodePattern) string {
	out := "("
	// Skips a name minted under [SyntheticSubqueryVarPrefix], exactly as
	// [NodePattern.String] does, so the two renderings of the same pattern cannot
	// disagree about whether an entity looks user-named.
	if userWritten(n.Variable) {
		out += quoteName(*n.Variable)
	}
	for _, l := range n.Labels {
		out += ":" + quoteName(l)
	}
	if n.Properties != nil {
		out += " " + p.expr(n.Properties)
	}
	out += ")"
	return out
}

// relationshipPattern mirrors [RelationshipPattern.String], quoting the variable
// and the types, and printing the property map through [printer.expr].
func (p printer) relationshipPattern(r *RelationshipPattern) string {
	inner := "["
	if userWritten(r.Variable) {
		inner += quoteName(*r.Variable)
	}
	for i, t := range r.Types {
		if i == 0 {
			inner += ":"
		} else {
			inner += "|"
		}
		inner += quoteName(t)
	}
	if r.Range != nil {
		inner += r.Range.String()
	}
	if r.Properties != nil {
		inner += " " + p.expr(r.Properties)
	}
	inner += "]"

	switch r.Direction {
	case RelDirectionOutgoing:
		return "-" + inner + "->"
	case RelDirectionIncoming:
		return "<-" + inner + "-"
	default:
		return "-" + inner + "-"
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Expressions
// ─────────────────────────────────────────────────────────────────────────────

// expr dispatches to a type-specific printer.  The only case that differs from
// the node's own String() method is StringLiteral, which is emitted as a
// double-quoted STRING_LITERAL so that it re-parses correctly.
//
// One branch per concrete Expression type; complexity is structural, not logical.
func (p printer) expr(e Expression) string {
	if e == nil {
		return ""
	}
	switch v := e.(type) {
	case *StringLiteral:
		return p.stringLiteral(v)
	case *IntLiteral:
		return v.String()
	case *FloatLiteral:
		return v.String()
	case *BoolLiteral:
		return v.String()
	case *NullLiteral:
		return v.String()
	case *Variable:
		return quoteName(v.Name)
	case *Parameter:
		return p.parameter(v)
	case *Property:
		return p.property(v)
	case *FunctionInvocation:
		return p.functionInvocation(v)
	case *BinaryOp:
		return p.binaryOp(v)
	case *UnaryOp:
		return p.unaryOp(v)
	case *CaseExpression:
		return p.caseExpression(v)
	case *ListComprehension:
		return p.listComprehension(v)
	case *PatternComprehension:
		return p.patternComprehension(v)
	case *ReduceExpr:
		return p.reduceExpr(v)
	case *LabelPredicate:
		return p.labelPredicate(v)
	case *MapProjection:
		return p.mapProjection(v)
	case *ExistsSubquery:
		return p.existsSubquery(v)
	case *CountSubquery:
		return p.countSubquery(v)
	case *CollectSubquery:
		return "COLLECT { " + p.query(v.Query) + " }"
	case *SubscriptExpr:
		return p.subscriptExpr(v)
	case *SliceExpr:
		return p.sliceExpr(v)
	case *ListLiteral:
		return p.listLiteral(v)
	case *MapLiteral:
		return p.mapLiteral(v)
	case *PathPattern:
		// PathPattern implements Expression (for pattern comprehensions, etc.).
		return p.pathPattern(v)
	default:
		// Safe fallback: if a new Expression type is added, use its String().
		return e.String()
	}
}

// stringEscaper is safe for concurrent use and never modified.
var stringEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`)

// stringLiteral emits the value enclosed in double-quotes with internal
// double-quotes, backslashes and line breaks escaped: the token holds no raw line
// break.  This produces a STRING_LITERAL token
// (not a CHAR_LITERAL), which the grammar accepts for any length.
func (p printer) stringLiteral(s *StringLiteral) string {
	return `"` + stringEscaper.Replace(s.Value) + `"`
}

// parameter writes $name. A name made only of decimal digits is the numLit form
// ($0) and is written bare; any other name is a symbol and quoted as needed.
func (p printer) parameter(prm *Parameter) string {
	if prm.Name != "" && strings.Trim(prm.Name, "0123456789") == "" {
		return "$" + prm.Name
	}
	return "$" + quoteName(prm.Name)
}

func (p printer) property(prop *Property) string {
	return p.receiver(prop.Receiver) + "." + quoteName(prop.Key)
}

func (p printer) labelPredicate(l *LabelPredicate) string {
	out := "(" + p.receiver(l.Receiver)
	for _, lbl := range l.Labels {
		out += ":" + quoteName(lbl)
	}
	return out + ")"
}

func (p printer) reduceExpr(r *ReduceExpr) string {
	return "reduce(" + quoteName(r.AccVar) + " = " + p.expr(r.Init) +
		", " + quoteName(r.ElemVar) + " IN " + p.expr(r.Source) +
		" | " + p.expr(r.Projection) + ")"
}

func (p printer) functionInvocation(f *FunctionInvocation) string {
	funcName := p.qualifiedName(f.Namespace, f.Name)

	if f.CountStar {
		return funcName + "(*)"
	}

	argParts := make([]string, len(f.Args))
	for i, a := range f.Args {
		argParts[i] = p.expr(a)
	}
	argStr := strings.Join(argParts, ", ")
	if f.Quantifier { // any(x IN list WHERE …), not `any`([x IN list WHERE …])
		funcName = f.Name
		argStr = strings.TrimSuffix(strings.TrimPrefix(argStr, "["), "]")
	}

	if f.Distinct {
		return funcName + "(DISTINCT " + argStr + ")"
	}
	return funcName + "(" + argStr + ")"
}

func (p printer) binaryOp(b *BinaryOp) string {
	return "(" + p.expr(b.Left) + " " + b.Operator + " " + p.expr(b.Right) + ")"
}

func (p printer) unaryOp(u *UnaryOp) string {
	switch u.Operator {
	case "IS NULL", "IS NOT NULL":
		return "(" + p.expr(u.Operand) + " " + u.Operator + ")"
	}
	if neg, number := negativeNumber(u.Operand); u.Operator == "-" && number && !neg {
		return "(-(" + p.expr(u.Operand) + "))" // `- 5` is the number -5 (rmp #4109)
	}
	return "(" + u.Operator + " " + p.expr(u.Operand) + ")"
}

// receiver writes the operand of a property lookup, a subscript or a label test, which bind
// tighter than a sign: `-5[0]` is `-(5[0])`.
func (p printer) receiver(e Expression) string {
	if neg, _ := negativeNumber(e); neg {
		return "(" + p.expr(e) + ")"
	}
	return p.expr(e)
}

// negativeNumber reports whether e is a number, and whether it is written with a minus.
func negativeNumber(e Expression) (negative, number bool) {
	switch n := e.(type) {
	case *IntLiteral:
		return n.Value < 0, true
	case *FloatLiteral:
		return math.Signbit(n.Value), true
	}
	return false, false
}

func (p printer) caseExpression(c *CaseExpression) string {
	out := "CASE"
	if c.Subject != nil {
		out += " " + p.expr(c.Subject)
	}
	for _, alt := range c.Alternatives {
		out += " WHEN " + p.expr(alt.Condition) + " THEN " + p.expr(alt.Consequent)
	}
	if c.ElseExpr != nil {
		out += " ELSE " + p.expr(c.ElseExpr)
	}
	out += " END"
	return out
}

func (p printer) listComprehension(lc *ListComprehension) string {
	out := "[" + quoteName(lc.Variable) + " IN " + p.expr(lc.Source)
	if lc.Predicate != nil {
		out += " WHERE " + p.expr(lc.Predicate)
	}
	if lc.Projection != nil {
		out += " | " + p.expr(lc.Projection)
	}
	out += "]"
	return out
}

func (p printer) patternComprehension(pc *PatternComprehension) string {
	out := "["
	if pc.Variable != nil {
		out += quoteName(*pc.Variable) + " = "
	}
	out += p.pathPattern(pc.Pattern)
	if pc.Predicate != nil {
		out += " WHERE " + p.expr(pc.Predicate)
	}
	out += " | " + p.expr(pc.Projection) + "]"
	return out
}

func (p printer) mapProjection(mp *MapProjection) string {
	parts := make([]string, len(mp.Items))
	for i, item := range mp.Items {
		if item.IsAll {
			parts[i] = ".*"
		} else if item.Value == nil {
			parts[i] = "." + quoteName(item.Key)
		} else if _, selector := item.Value.(*Variable); item.Key != "" || !selector {
			// A literal entry. Key "" with a non-variable value can only come
			// from an entry whose key is the empty name (`` ``: 1``); with a
			// variable value it is indistinguishable from the variable selector,
			// to which both spellings parse.
			parts[i] = quoteName(item.Key) + ": " + p.expr(item.Value)
		} else {
			parts[i] = p.expr(item.Value)
		}
	}
	return p.expr(mp.Subject) + " {" + strings.Join(parts, ", ") + "}"
}

// optionalWhere writes the WHERE of a pattern subquery, or nothing.
func (p printer) optionalWhere(w *Where) string {
	if w == nil {
		return ""
	}
	return " " + p.whereClause(w)
}

func (p printer) existsSubquery(e *ExistsSubquery) string {
	if e.Call {
		return "exists(" + p.pattern(e.Pattern) + ")"
	}
	if e.Pattern != nil {
		return "EXISTS { " + p.pattern(e.Pattern) + p.optionalWhere(e.Where) + " }"
	}
	return "EXISTS { " + p.query(e.Query) + " }"
}

func (p printer) countSubquery(c *CountSubquery) string {
	if c.Pattern != nil {
		return "COUNT { " + p.pattern(c.Pattern) + p.optionalWhere(c.Where) + " }"
	}
	return "COUNT { " + p.query(c.Query) + " }"
}

func (p printer) subscriptExpr(s *SubscriptExpr) string {
	return p.receiver(s.Expr) + "[" + p.expr(s.Index) + "]"
}

func (p printer) sliceExpr(s *SliceExpr) string {
	out := p.receiver(s.Expr) + "["
	if s.From != nil {
		out += p.expr(s.From)
	}
	out += ".."
	if s.To != nil {
		out += p.expr(s.To)
	}
	out += "]"
	return out
}

func (p printer) listLiteral(ll *ListLiteral) string {
	parts := make([]string, len(ll.Elements))
	for i, e := range ll.Elements {
		parts[i] = p.expr(e)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func (p printer) mapLiteral(ml *MapLiteral) string {
	if len(ml.Keys) == 0 {
		return "{}"
	}
	parts := make([]string, len(ml.Keys))
	for i, k := range ml.Keys {
		parts[i] = quoteName(k) + ": " + p.expr(ml.Values[i])
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// ─────────────────────────────────────────────────────────────────────────────
// Names
// ─────────────────────────────────────────────────────────────────────────────

// quoteName returns name in the form the parser reads back as the same name:
// bare when it is a valid unescaped symbolic name, otherwise enclosed in
// backticks with every backtick inside doubled — openCypher's
// EscapedSymbolicName (opencypher/openCypher 1.0.0-M23, basic-grammar.xml:
// "Backticks are escaped with double backticks"). It is the inverse of the
// parser's unescapeSymbolicName (cypher/parser/visitor.go), so
// unescapeSymbolicName(quoteName(s)) == s for every s (rmp #3178).
func quoteName(name string) string {
	if isBareSymbolicName(name) {
		return name
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// isBareSymbolicName reports whether name lexes, unquoted, as one token the
// grammar's symbol rule accepts: an ID (CypherLexer.g4 ID: LetterOrDigit+, with
// Letter = [a-z_] case-insensitively or any code point above U+007F) that does
// not start with a digit, and is not a keyword other than those symbol admits.
//
// A leading digit is refused although ID would match it, because in property
// position `n.1a` lexes the `.1` as a FLOAT. Refusing more than strictly needed
// is harmless: a quoted name always denotes the same name.
func isBareSymbolicName(name string) bool {
	if name == "" || !utf8.ValidString(name) {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', r >= utf8.RuneSelf:
		case '0' <= r && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return !isReservedKeyword(name)
}

// maxKeywordLen is the length of the longest keyword in reservedKeywords.
const maxKeywordLen = len("DESCENDING")

// reservedKeywords holds, upper-cased, every keyword token of CypherLexer.g4 that
// the grammar's symbol rule does NOT accept, so a name spelled like one must be
// quoted to be read as a name. The keywords symbol does accept (COUNT, FILTER,
// EXTRACT, ANY, NONE, SINGLE, EXPLAIN, PROFILE, REDUCE) stay bare. The lexer is
// caseInsensitive, hence the upper-case comparison. The parser test
// TestPrint_QuotesEveryLexerKeyword fails if a keyword is added to the lexer and
// not here. Read-only after initialisation.
var reservedKeywords = map[string]struct{}{
	"CALL": {}, "YIELD": {}, "ALL": {}, "ASC": {}, "ASCENDING": {}, "BY": {},
	"CREATE": {}, "DELETE": {}, "DESC": {}, "DESCENDING": {}, "DETACH": {},
	"EXISTS": {}, "LIMIT": {}, "MATCH": {}, "MERGE": {}, "ON": {}, "OPTIONAL": {},
	"ORDER": {}, "REMOVE": {}, "RETURN": {}, "SET": {}, "SKIP": {}, "WHERE": {},
	"WITH": {}, "UNION": {}, "UNWIND": {}, "AND": {}, "AS": {}, "CONTAINS": {},
	"DISTINCT": {}, "ENDS": {}, "IN": {}, "IS": {}, "NOT": {}, "OR": {},
	"STARTS": {}, "XOR": {}, "FALSE": {}, "TRUE": {}, "NULL": {}, "CONSTRAINT": {},
	"DO": {}, "FOR": {}, "REQUIRE": {}, "UNIQUE": {}, "CASE": {}, "WHEN": {},
	"THEN": {}, "ELSE": {}, "END": {}, "MANDATORY": {}, "SCALAR": {}, "OF": {},
	"ADD": {}, "DROP": {}, "FOREACH": {},
}

// isReservedKeyword reports whether name, compared case-insensitively, is one of
// reservedKeywords. It does not allocate.
func isReservedKeyword(name string) bool {
	if len(name) > maxKeywordLen {
		return false
	}
	var buf [maxKeywordLen]byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		if 'a' <= c && c <= 'z' {
			c -= 'a' - 'A'
		}
		buf[i] = c
	}
	_, ok := reservedKeywords[string(buf[:len(name)])]
	return ok
}
