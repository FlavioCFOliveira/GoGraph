// Package ast defines the Abstract Syntax Tree (AST) for openCypher 9.
//
// Every production reachable in the read + write + DDL + procedure scope is
// represented here (FOREACH, CALL{}, and multi-graph syntax are excluded).
// The AST is the IR-input contract consumed by later compiler stages (semantic
// analysis, planning, execution).
//
// All types embed a [Position] struct for source-location tracking; the fields
// are populated by the parser in a later task.
//
// Concurrency: AST nodes are value types produced once by the parser and then
// treated as immutable. Concurrent reads are safe without external locking.
package ast

import (
	"fmt"
	"strings"
)

// Position carries the source location of an AST node.
// Fields are populated by the parser (task 208); zero values are acceptable
// during construction.
type Position struct {
	Line   uint32
	Column uint32
	Offset uint32
}

// String returns "line:col" for diagnostic output.
func (p Position) String() string {
	return fmt.Sprintf("%d:%d", p.Line, p.Column)
}

// ----------------------------------------------------------------------------
// Core interfaces
// ----------------------------------------------------------------------------

// Node is the root interface implemented by every AST node.
// String returns a canonical Cypher representation.
type Node interface {
	// astNode is an unexported marker that prevents accidental external
	// implementation of this interface.
	astNode()
	String() string
}

// Expression is implemented by every AST node that can appear in an
// expression context (right-hand sides, WHERE predicates, RETURN items, etc.).
type Expression interface {
	Node
	exprNode()
}

// Clause is implemented by every top-level clause node.
type Clause interface {
	Node
	clauseNode()
}

// ReadingClause is implemented by clauses that read from the graph without
// modifying it: MATCH, OPTIONAL MATCH, UNWIND, CALL (read-only).
type ReadingClause interface {
	Clause
	readingClause()
}

// UpdatingClause is implemented by clauses that mutate the graph:
// CREATE, MERGE, SET, REMOVE, DELETE, DETACH DELETE, CALL (write).
type UpdatingClause interface {
	Clause
	updatingClause()
}

// ProjectionItem represents a single item in a RETURN or WITH projection,
// optionally aliased.
type ProjectionItem struct {
	Expr  Expression
	Alias *string // nil when no AS alias is present
	// Text is the expression's source text exactly as the query wrote it —
	// letter case, spacing and quoting included — for an item without an alias,
	// and "" otherwise. An unaliased projection item is named by its source
	// text: the openCypher TCK expects `RETURN cOuNt( * )` to produce a column
	// named `cOuNt( * )` (Return4 [4]–[6]) and `RETURN m:TYPE` one named
	// `m:TYPE` (Graph5 [5]). The parser fills it; it is "" for an AST built by
	// hand, and then the column is named by rendering Expr. Read-only after
	// parsing, like every AST field.
	Text   string
	Pos    Position
	EndPos Position
}

// String returns the Cypher representation of a projection item.
func (p *ProjectionItem) String() string {
	if p.Alias != nil {
		return p.Expr.String() + " AS " + *p.Alias
	}
	return p.Expr.String()
}

// SortItem represents a single ORDER BY term.
type SortItem struct {
	Expr       Expression
	Pos        Position
	EndPos     Position
	Descending bool
}

// String returns the Cypher representation of a sort item.
func (s *SortItem) String() string {
	if s.Descending {
		return s.Expr.String() + " DESC"
	}
	return s.Expr.String() + " ASC"
}

// Projection carries the column list shared by RETURN and WITH.
type Projection struct {
	Skip     Expression // nil if absent
	Limit    Expression // nil if absent
	Items    []*ProjectionItem
	OrderBy  []*SortItem
	Pos      Position
	EndPos   Position
	Distinct bool
	All      bool // SELECT *
}

// String returns the Cypher representation of the projection body (without the
// leading RETURN / WITH keyword).
func (p *Projection) String() string {
	return p.text((*ProjectionItem).String, (*SortItem).String, Expression.String)
}

// text writes p with item, key and bound for its parts, into one buffer: joined one by one, the
// items took time with the square of their number (rmp #4131).
func (p *Projection) text(item func(*ProjectionItem) string, key func(*SortItem) string, bound func(Expression) string) string {
	var b strings.Builder
	if p.Distinct {
		b.WriteString("DISTINCT ")
	}
	if p.All {
		b.WriteByte('*')
	}
	for i, it := range p.Items {
		if i > 0 || p.All {
			b.WriteString(", ")
		}
		b.WriteString(item(it))
	}
	for i, s := range p.OrderBy {
		if i == 0 {
			b.WriteString(" ORDER BY ")
		} else {
			b.WriteString(", ")
		}
		b.WriteString(key(s))
	}
	if p.Skip != nil {
		b.WriteString(" SKIP ")
		b.WriteString(bound(p.Skip))
	}
	if p.Limit != nil {
		b.WriteString(" LIMIT ")
		b.WriteString(bound(p.Limit))
	}
	return b.String()
}

// withLabels returns target followed by a colon and name(l) for each label l, written into one
// buffer.
func withLabels(target string, labels []string, name func(string) string) string {
	var b strings.Builder
	b.WriteString(target)
	for _, l := range labels {
		b.WriteByte(':')
		b.WriteString(name(l))
	}
	return b.String()
}

// asWritten returns name: the String methods quote none.
func asWritten(name string) string { return name }

// SetItem represents one assignment in a SET clause: variable.property = expr
// or label assignment patterns.
type SetItem struct {
	Target   Expression // Property or Variable
	Value    Expression // right-hand side; nil for label-set forms
	Operator string     // "=", "+=", or "" for label operations
	Labels   []string   // populated for SET n:Label1:Label2 form
	Pos      Position
	EndPos   Position
}

// String returns the Cypher representation of a SET assignment.
func (s *SetItem) String() string {
	if len(s.Labels) > 0 {
		return withLabels(s.Target.String(), s.Labels, asWritten)
	}
	return s.Target.String() + " " + s.Operator + " " + s.Value.String()
}

// RemoveItem represents one item in a REMOVE clause.
type RemoveItem struct {
	Target Expression // Property or Variable
	Labels []string   // populated for REMOVE n:Label form
	Pos    Position
	EndPos Position
}

// String returns the Cypher representation of a REMOVE item.
func (r *RemoveItem) String() string {
	if len(r.Labels) > 0 {
		return withLabels(r.Target.String(), r.Labels, asWritten)
	}
	return r.Target.String()
}
