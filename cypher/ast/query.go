package ast

import "strings"

// ----------------------------------------------------------------------------
// Query-level nodes
// ----------------------------------------------------------------------------

// Query is the top-level AST node.  A query is either a single query or a
// UNION of single queries.
type Query interface {
	Node
	queryNode()
}

// SingleQuery is a sequence of reading and updating clauses, terminated by an
// optional RETURN.
type SingleQuery struct {
	Return          *Return // nil when the query has no RETURN
	ReadingClauses  []ReadingClause
	UpdatingClauses []UpdatingClause
	With            []*With // WITH clauses that appear before RETURN
	// LeadingClauseCount records how many ReadingClauses precede the first
	// With clause in the original query text.  Only meaningful when
	// LeadingCountSet is true; set by the parser for MultiPartQ queries.
	// Used by the IR translator to interleave reading clauses and WITH clauses
	// in the correct order: leading[0..LeadingClauseCount-1] → With[*] →
	// trailing[LeadingClauseCount..].
	//
	// When LeadingCountSet is false (the zero value, or manually-constructed
	// ASTs), the translator falls back to the legacy order: all ReadingClauses
	// first, then all With clauses.
	LeadingClauseCount int
	Pos                Position
	EndPos             Position
	// LeadingCountSet is true when the parser has explicitly populated
	// LeadingClauseCount.  False for SinglePartQ queries and for AST nodes
	// constructed directly in tests without going through the parser.
	LeadingCountSet bool
}

// OtherWith returns the WITH clauses ReadingClauses does not hold. A parsed query has its
// WITH clauses in both lists, so a walk that follows both visits each twice, and those of
// nested subqueries twice as often at every level: follow ReadingClauses and OtherWith
// (rmp #4046).
func (q *SingleQuery) OtherWith() []*With {
	if q.LeadingCountSet {
		return nil
	}
	return q.With
}

func (*SingleQuery) astNode()   {}
func (*SingleQuery) queryNode() {}

// String returns the Cypher representation of the single query.
func (q *SingleQuery) String() string {
	var parts []string
	for _, r := range q.ReadingClauses {
		parts = append(parts, r.String())
	}
	// When LeadingCountSet is true (parser-generated MultiPartQ queries), WITH
	// clauses are already embedded in ReadingClauses in document order, so we
	// skip q.With here to avoid printing them twice.  For manually-constructed
	// ASTs (LeadingCountSet == false), q.With holds the WITH clauses and must
	// be printed.
	for _, w := range q.OtherWith() {
		parts = append(parts, w.String())
	}
	for _, u := range q.UpdatingClauses {
		parts = append(parts, u.String())
	}
	if q.Return != nil {
		parts = append(parts, q.Return.String())
	}
	return strings.Join(parts, " ")
}

// MultiQuery is a UNION of SingleQuery nodes.
type MultiQuery struct {
	Parts  []*SingleQuery
	Pos    Position
	EndPos Position
	All    bool // true for UNION ALL; false for UNION (deduplicating)
}

func (*MultiQuery) astNode()   {}
func (*MultiQuery) queryNode() {}

// QueryBranches returns the branches of q in document order: q itself for a
// *SingleQuery, every UNION branch for a *MultiQuery, and nil for a nil q. It
// is the one enumeration every consumer of a subquery body
// ([ExistsSubquery.Query], [CountSubquery.Query]) walks, so a UNION body is
// visited in full rather than through its first branch alone.
func QueryBranches(q Query) []*SingleQuery {
	switch v := q.(type) {
	case *SingleQuery:
		if v == nil {
			return nil
		}
		return []*SingleQuery{v}
	case *MultiQuery:
		if v == nil {
			return nil
		}
		return v.Parts
	default:
		return nil
	}
}

// String returns the Cypher UNION query.
func (m *MultiQuery) String() string {
	if len(m.Parts) == 0 {
		return ""
	}
	keyword := " UNION "
	if m.All {
		keyword = " UNION ALL "
	}
	parts := make([]string, len(m.Parts))
	for i, p := range m.Parts {
		parts[i] = p.String()
	}
	return strings.Join(parts, keyword)
}

// Union is a standalone UNION clause (used as an intermediate representation
// for some parsing strategies).  MultiQuery is preferred for the final AST.
type Union struct {
	Query  *SingleQuery
	Pos    Position
	EndPos Position
	All    bool
}

func (*Union) astNode()       {}
func (*Union) clauseNode()    {}
func (*Union) readingClause() {}

// String returns the UNION clause.
func (u *Union) String() string {
	if u.All {
		return "UNION ALL " + u.Query.String()
	}
	return "UNION " + u.Query.String()
}

// Return is a RETURN clause.
type Return struct {
	Projection *Projection
	Pos        Position
	EndPos     Position
}

func (*Return) astNode()       {}
func (*Return) clauseNode()    {}
func (*Return) readingClause() {}

// String returns the RETURN clause.
func (r *Return) String() string { return "RETURN " + r.Projection.String() }

// With is a WITH clause, used for intermediate projections and filtering.
type With struct {
	Projection *Projection
	Where      *Where // nil when no WHERE predicate
	Pos        Position
	EndPos     Position
}

func (*With) astNode()       {}
func (*With) clauseNode()    {}
func (*With) readingClause() {}

// String returns the WITH clause.
func (w *With) String() string {
	out := "WITH " + w.Projection.String()
	if w.Where != nil {
		out += " " + w.Where.String()
	}
	return out
}

// Unwind is an UNWIND clause: UNWIND expr AS variable.
type Unwind struct {
	Expr     Expression
	Variable string
	Pos      Position
	EndPos   Position
}

func (*Unwind) astNode()       {}
func (*Unwind) clauseNode()    {}
func (*Unwind) readingClause() {}

// String returns the UNWIND clause.
func (u *Unwind) String() string {
	return "UNWIND " + u.Expr.String() + " AS " + u.Variable
}
