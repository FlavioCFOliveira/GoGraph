package ast

import "strings"

// ----------------------------------------------------------------------------
// Clause nodes
// ----------------------------------------------------------------------------

// Where represents a WHERE predicate attached to MATCH, WITH, or similar.
// It is modelled as a standalone node rather than a field because it can carry
// its own position and is shared between reading and filtering clauses.
type Where struct {
	Predicate Expression
	Pos       Position
	EndPos    Position
}

func (*Where) astNode()       {}
func (*Where) clauseNode()    {}
func (*Where) readingClause() {}

// String returns the WHERE clause.
func (w *Where) String() string { return "WHERE " + w.Predicate.String() }

// Match is a MATCH clause.
type Match struct {
	Pattern *Pattern
	Where   *Where // nil when no WHERE predicate
	// Hints are the planner hints written between the pattern and WHERE (rmp
	// #2165), in source order; nil when none.
	Hints  []Hint
	Pos    Position
	EndPos Position
}

func (*Match) astNode()       {}
func (*Match) clauseNode()    {}
func (*Match) readingClause() {}

// String returns the MATCH clause.
func (m *Match) String() string {
	out := "MATCH " + m.Pattern.String() + hintsString(m.Hints)
	if m.Where != nil {
		out += " " + m.Where.String()
	}
	return out
}

// OptionalMatch is an OPTIONAL MATCH clause.
type OptionalMatch struct {
	Pattern *Pattern
	Where   *Where // nil when no WHERE predicate
	// Hints are the planner hints written between the pattern and WHERE (rmp
	// #2165), in source order; nil when none.
	Hints  []Hint
	Pos    Position
	EndPos Position
}

func (*OptionalMatch) astNode()       {}
func (*OptionalMatch) clauseNode()    {}
func (*OptionalMatch) readingClause() {}

// String returns the OPTIONAL MATCH clause.
func (o *OptionalMatch) String() string {
	out := "OPTIONAL MATCH " + o.Pattern.String() + hintsString(o.Hints)
	if o.Where != nil {
		out += " " + o.Where.String()
	}
	return out
}

// Create is a CREATE clause.
type Create struct {
	Pattern *Pattern
	Pos     Position
	EndPos  Position
}

func (*Create) astNode()        {}
func (*Create) clauseNode()     {}
func (*Create) updatingClause() {}

// String returns the CREATE clause.
func (c *Create) String() string { return "CREATE " + c.Pattern.String() }

// Merge is a MERGE clause, with optional ON CREATE and ON MATCH actions.
type Merge struct {
	Pattern  *PathPattern
	OnCreate []*SetItem // actions on ON CREATE SET
	OnMatch  []*SetItem // actions on ON MATCH SET
	Pos      Position
	EndPos   Position
}

func (*Merge) astNode()        {}
func (*Merge) clauseNode()     {}
func (*Merge) updatingClause() {}

// String returns the MERGE clause.
func (m *Merge) String() string {
	out := "MERGE " + m.Pattern.String()
	if len(m.OnCreate) > 0 {
		parts := make([]string, len(m.OnCreate))
		for i, s := range m.OnCreate {
			parts[i] = s.String()
		}
		out += " ON CREATE SET " + strings.Join(parts, ", ")
	}
	if len(m.OnMatch) > 0 {
		parts := make([]string, len(m.OnMatch))
		for i, s := range m.OnMatch {
			parts[i] = s.String()
		}
		out += " ON MATCH SET " + strings.Join(parts, ", ")
	}
	return out
}

// Set is a SET clause.
type Set struct {
	Items  []*SetItem
	Pos    Position
	EndPos Position
}

func (*Set) astNode()        {}
func (*Set) clauseNode()     {}
func (*Set) updatingClause() {}

// String returns the SET clause.
func (s *Set) String() string {
	parts := make([]string, len(s.Items))
	for i, item := range s.Items {
		parts[i] = item.String()
	}
	return "SET " + strings.Join(parts, ", ")
}

// Remove is a REMOVE clause.
type Remove struct {
	Items  []*RemoveItem
	Pos    Position
	EndPos Position
}

func (*Remove) astNode()        {}
func (*Remove) clauseNode()     {}
func (*Remove) updatingClause() {}

// String returns the REMOVE clause.
func (r *Remove) String() string {
	parts := make([]string, len(r.Items))
	for i, item := range r.Items {
		parts[i] = item.String()
	}
	return "REMOVE " + strings.Join(parts, ", ")
}

// Delete is a DELETE clause.
type Delete struct {
	Expressions []Expression
	Pos         Position
	EndPos      Position
}

func (*Delete) astNode()        {}
func (*Delete) clauseNode()     {}
func (*Delete) updatingClause() {}

// String returns the DELETE clause.
func (d *Delete) String() string {
	parts := make([]string, len(d.Expressions))
	for i, e := range d.Expressions {
		parts[i] = e.String()
	}
	return "DELETE " + strings.Join(parts, ", ")
}

// Foreach is a FOREACH clause: FOREACH (var IN expr | updatingClause+). For
// each element of the list the expression yields, the loop variable Var is
// bound to that element and every clause in Body is executed as a side-effect;
// FOREACH does not change the surrounding query's row cardinality.
type Foreach struct {
	Expr   Expression       // the list the loop iterates over
	Var    string           // the loop variable, scoped to Body
	Body   []UpdatingClause // updating clauses run per element
	Pos    Position
	EndPos Position
}

func (*Foreach) astNode()        {}
func (*Foreach) clauseNode()     {}
func (*Foreach) updatingClause() {}

// String returns the FOREACH clause.
func (f *Foreach) String() string {
	parts := make([]string, len(f.Body))
	for i, c := range f.Body {
		parts[i] = c.String()
	}
	return "FOREACH (" + f.Var + " IN " + f.Expr.String() + " | " + strings.Join(parts, " ") + ")"
}

// DetachDelete is a DETACH DELETE clause.
type DetachDelete struct {
	Expressions []Expression
	Pos         Position
	EndPos      Position
}

func (*DetachDelete) astNode()        {}
func (*DetachDelete) clauseNode()     {}
func (*DetachDelete) updatingClause() {}

// String returns the DETACH DELETE clause.
func (d *DetachDelete) String() string {
	parts := make([]string, len(d.Expressions))
	for i, e := range d.Expressions {
		parts[i] = e.String()
	}
	return "DETACH DELETE " + strings.Join(parts, ", ")
}

// YieldItem represents a single item in a YIELD clause.
type YieldItem struct {
	Alias  *string // nil when no AS alias
	Name   string
	Pos    Position
	EndPos Position
}

// String returns the YIELD item.
func (y *YieldItem) String() string {
	if y.Alias != nil {
		return y.Name + " AS " + *y.Alias
	}
	return y.Name
}

// Call is a CALL procedure clause.
//
//	CALL namespace.procedure(args) YIELD items WHERE predicate
type Call struct {
	Where     *Where // nil when no WHERE predicate on YIELD
	Procedure string
	Namespace []string
	Args      []Expression // nil or empty means no argument list
	Yield     []*YieldItem // nil means no YIELD clause; empty slice means YIELD *
	Pos       Position
	EndPos    Position
}

func (*Call) astNode()        {}
func (*Call) clauseNode()     {}
func (*Call) readingClause()  {}
func (*Call) updatingClause() {}

// String returns the CALL clause.
func (c *Call) String() string {
	parts := make([]string, 0, len(c.Namespace)+1)
	parts = append(parts, c.Namespace...)
	parts = append(parts, c.Procedure)
	out := "CALL " + strings.Join(parts, ".")

	if c.Args != nil {
		argParts := make([]string, len(c.Args))
		for i, a := range c.Args {
			argParts[i] = a.String()
		}
		out += "(" + strings.Join(argParts, ", ") + ")"
	}

	if c.Yield != nil {
		if len(c.Yield) == 0 {
			out += " YIELD *"
		} else {
			yieldParts := make([]string, len(c.Yield))
			for i, y := range c.Yield {
				yieldParts[i] = y.String()
			}
			out += " YIELD " + strings.Join(yieldParts, ", ")
		}
	}

	if c.Where != nil {
		out += " " + c.Where.String()
	}
	return out
}

// CallSubquery is a CALL { … } inline subquery clause (rmp #2046).
//
// The body runs once per incoming row. A body ending in RETURN is a returning
// subquery: each row it produces is appended to the incoming row, so an
// incoming row for which the body produces no row is dropped. A body with no
// RETURN is a unit subquery: it runs for its side effects and the incoming row
// passes through unchanged.
//
// Outer variables are visible inside the body only when the body imports them
// through an importing WITH, the leading `WITH a, b` that [ImportingWith]
// recognises. Each UNION branch imports for itself.
//
// With InTransactions set, the clause is `CALL { … } IN TRANSACTIONS [OF n
// ROWS]` (rmp #3201): the body runs over batches of incoming rows and each
// batch commits in a transaction of its own.
type CallSubquery struct {
	// Query is the body: a *SingleQuery for a one-branch body and a *MultiQuery
	// for a UNION body. [QueryBranches] enumerates the branches of either shape.
	Query Query
	// BatchSize is the `OF n ROWS` expression, an *IntLiteral or a *Parameter;
	// nil when the clause has no OF part or is not IN TRANSACTIONS.
	BatchSize Expression
	Pos       Position
	EndPos    Position
	// InTransactions reports the `IN TRANSACTIONS` suffix.
	InTransactions bool
}

func (*CallSubquery) astNode()       {}
func (*CallSubquery) clauseNode()    {}
func (*CallSubquery) readingClause() {}

// String returns the CALL subquery clause.
func (c *CallSubquery) String() string {
	out := "CALL { " + c.Query.String() + " }"
	if c.InTransactions {
		out += " IN TRANSACTIONS"
		if c.BatchSize != nil {
			out += " OF " + c.BatchSize.String() + " ROWS"
		}
	}
	return out
}

// ImportingWith returns the importing WITH of one branch of a CALL { … } body,
// together with the outer variables it imports, or (nil, nil) when the branch
// has none.
//
// A WITH is importing when it is the branch's first clause and every one of its
// items is a bare variable reference projected under its own name (`WITH a, b`,
// or the equivalent `WITH a AS a`). This is the shape the Neo4j Cypher 5 manual
// gives the importing WITH ("must be the first clause of a subquery"; "should
// consist only of simple references to outside variables"). A leading WITH of
// any other shape is an ordinary WITH evaluated in the body's own, initially
// empty, scope. The clauses the manual forbids after an importing WITH
// (DISTINCT, ORDER BY, WHERE, SKIP, LIMIT) do not change the classification;
// the semantic analyser rejects them.
func ImportingWith(q *SingleQuery) (*With, []string) {
	if q == nil {
		return nil, nil
	}
	var (
		first     Node
		firstAt   uint32
		haveFirst bool
	)
	consider := func(n Node, at uint32) {
		if !haveFirst || at < firstAt {
			first, firstAt, haveFirst = n, at, true
		}
	}
	for _, rc := range q.ReadingClauses {
		consider(rc, clauseOffset(rc))
	}
	if !q.LeadingCountSet {
		for _, w := range q.With {
			consider(w, w.Pos.Offset)
		}
	}
	for _, uc := range q.UpdatingClauses {
		consider(uc, clauseOffset(uc))
	}
	w, ok := first.(*With)
	if !ok || w.Projection == nil || w.Projection.All || len(w.Projection.Items) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(w.Projection.Items))
	for _, item := range w.Projection.Items {
		v, isVar := item.Expr.(*Variable)
		if !isVar || (item.Alias != nil && *item.Alias != v.Name) {
			return nil, nil
		}
		names = append(names, v.Name)
	}
	return w, names
}

// clauseOffset returns the source offset of a clause node, or 0 for a node
// that carries no position.
func clauseOffset(n Node) uint32 {
	switch v := n.(type) {
	case *Match:
		return v.Pos.Offset
	case *OptionalMatch:
		return v.Pos.Offset
	case *Unwind:
		return v.Pos.Offset
	case *With:
		return v.Pos.Offset
	case *Return:
		return v.Pos.Offset
	case *Call:
		return v.Pos.Offset
	case *CallSubquery:
		return v.Pos.Offset
	case *Create:
		return v.Pos.Offset
	case *Merge:
		return v.Pos.Offset
	case *Set:
		return v.Pos.Offset
	case *Remove:
		return v.Pos.Offset
	case *Delete:
		return v.Pos.Offset
	case *DetachDelete:
		return v.Pos.Offset
	case *Foreach:
		return v.Pos.Offset
	}
	return 0
}
