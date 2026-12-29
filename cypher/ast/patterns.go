package ast

import "strings"

// ----------------------------------------------------------------------------
// Relationship direction
// ----------------------------------------------------------------------------

// RelDirection indicates the directionality of a relationship pattern.
type RelDirection int8

const (
	// RelDirectionNone means the relationship has no specified direction: -[r]-
	RelDirectionNone RelDirection = iota
	// RelDirectionOutgoing means left-to-right: -[r]->
	RelDirectionOutgoing
	// RelDirectionIncoming means right-to-left: <-[r]-
	RelDirectionIncoming
)

// String returns the Cypher token pair for the direction (left side, right side).
func (d RelDirection) String() string {
	switch d {
	case RelDirectionOutgoing:
		return "outgoing"
	case RelDirectionIncoming:
		return "incoming"
	default:
		return "none"
	}
}

// ----------------------------------------------------------------------------
// Pattern nodes
// ----------------------------------------------------------------------------

// NodePattern represents a node within a path pattern: (n:Label {prop: val}).
type NodePattern struct {
	Properties Expression // nil or a MapLiteral / Parameter
	Variable   *string    // nil when anonymous
	Labels     []string   // zero or more labels
	Pos        Position
	EndPos     Position
}

func (*NodePattern) astNode() {}

// SyntheticSubqueryVarPrefix marks a variable name GoGraph minted for an
// anonymous entity inside an EXISTS { } / COUNT { } subquery body, before the AST
// reaches the plan cache (see ir.NameSubqueryAnonymousEntities). It is declared
// here, in the package that RENDERS patterns, because rendering is the one place
// that must be able to tell such a name from one the user wrote.
//
// Rendering skips it. The rendered form of an un-aliased projection is the
// default result-column name, so printing an engine-internal name there would
// change a public map key: `RETURN COUNT { (n)-[:K]->(:P) }` produced the column
// `COUNT { (n)-[__anon_sq_1:K]->(__anon_sq_0:P) }` instead of the text the user
// wrote (rmp #2508). The openCypher TCK cannot catch this — it has no un-aliased
// RETURN EXISTS{}/COUNT{} scenario at all — so [TestSubqueryColumnNames_2508]
// guards it instead.
//
// Only THIS prefix is skipped, never the plain `__anon_` the translation walk
// mints. Those names predate the pass and are already rendered — most visibly by
// ir.NewMerge, which uses a MERGE pattern's rendering as the operator's identity
// — so suppressing them would change behaviour rather than preserve it.
const SyntheticSubqueryVarPrefix = "__anon_sq_"

// userWritten reports whether v is a variable name to render: present, and not
// one GoGraph minted for the user under [SyntheticSubqueryVarPrefix].
func userWritten(v *string) bool {
	return v != nil && !strings.HasPrefix(*v, SyntheticSubqueryVarPrefix)
}

// String returns the Cypher node pattern.
func (n *NodePattern) String() string {
	var b strings.Builder
	b.WriteByte('(')
	if userWritten(n.Variable) {
		b.WriteString(*n.Variable)
	}
	for _, l := range n.Labels {
		b.WriteString(":" + l)
	}
	if n.Properties != nil {
		b.WriteString(" " + n.Properties.String())
	}
	b.WriteByte(')')
	return b.String()
}

// RangeQuantifier represents a variable-length range on a relationship: *1..3.
type RangeQuantifier struct {
	Min    *int64 // nil means no lower bound specified
	Max    *int64 // nil means no upper bound specified
	Pos    Position
	EndPos Position
}

// String returns the Cypher range quantifier.
func (r *RangeQuantifier) String() string {
	if r.Min == nil && r.Max == nil {
		return "*"
	}
	out := "*"
	if r.Min != nil {
		out += intStr(*r.Min)
	}
	out += ".."
	if r.Max != nil {
		out += intStr(*r.Max)
	}
	return out
}

// intStr converts an int64 to its decimal string.
func intStr(v int64) string {
	return (&IntLiteral{Value: v}).String()
}

// RelationshipPattern represents a relationship within a path pattern.
//
//	-[r:REL_TYPE {prop: val}]->
type RelationshipPattern struct {
	Properties Expression       // nil or MapLiteral / Parameter
	Variable   *string          // nil when anonymous
	Range      *RangeQuantifier // nil for fixed-length
	Types      []string         // zero or more relationship types (OR semantics)
	Pos        Position
	EndPos     Position
	Direction  RelDirection
}

func (*RelationshipPattern) astNode() {}

// String returns the Cypher relationship pattern (including direction arrows).
func (r *RelationshipPattern) String() string {
	props := ""
	if r.Properties != nil {
		props = r.Properties.String()
	}
	return r.text(asWritten, props)
}

// text writes r with name for each of its names and props for its property map. It writes into
// one buffer: joined one by one, a list of types took time with the square of its length
// (rmp #4131).
func (r *RelationshipPattern) text(name func(string) string, props string) string {
	var b strings.Builder
	if r.Direction == RelDirectionIncoming {
		b.WriteByte('<')
	}
	b.WriteString("-[")
	if userWritten(r.Variable) {
		b.WriteString(name(*r.Variable))
	}
	for i, t := range r.Types {
		if i == 0 {
			b.WriteByte(':')
		} else {
			b.WriteByte('|')
		}
		b.WriteString(name(t))
	}
	if r.Range != nil {
		b.WriteString(r.Range.String())
	}
	if r.Properties != nil {
		b.WriteByte(' ')
		b.WriteString(props)
	}
	b.WriteString("]-")
	if r.Direction == RelDirectionOutgoing {
		b.WriteByte('>')
	}
	return b.String()
}

// PathElement is one alternating step in a path: node (rel node)*.
// It holds exactly one NodePattern followed by zero or more (rel, node) pairs.
type PathElement struct {
	Node         *NodePattern
	Relationship *RelationshipPattern // nil for the first node
	Next         *PathElement         // nil for the last node
}

// ShortestKind classifies a path pattern wrapped in shortestPath(...) or
// allShortestPaths(...). ShortestNone (the zero value) means an ordinary
// (non-shortest) path.
type ShortestKind uint8

const (
	// ShortestNone is an ordinary path pattern (no shortest-path wrapper).
	ShortestNone ShortestKind = iota
	// ShortestSingle is shortestPath(...): a single minimum-hop path.
	ShortestSingle
	// ShortestAll is allShortestPaths(...): every minimum-hop path.
	ShortestAll
)

// PathPattern represents a single path within a pattern:
// (a)-[r]->(b)-[s]->(c).
type PathPattern struct {
	Variable *string      // path variable, nil when absent
	Head     *PathElement // linked list of alternating node/rel steps
	Pos      Position
	EndPos   Position
	// Shortest classifies a shortestPath()/allShortestPaths() wrapper around
	// this path (ShortestNone for an ordinary path).
	Shortest ShortestKind
}

func (*PathPattern) astNode()  {}
func (*PathPattern) exprNode() {}

// String returns the Cypher path pattern, re-wrapping a shortestPath /
// allShortestPaths pattern in its function form so the rendering round-trips.
func (p *PathPattern) String() string {
	out := ""
	if p.Variable != nil {
		out += *p.Variable + " = "
	}
	var inner strings.Builder
	for el := p.Head; el != nil; el = el.Next {
		if el.Relationship != nil {
			inner.WriteString(el.Relationship.String())
		}
		if el.Node != nil {
			inner.WriteString(el.Node.String())
		}
	}
	switch p.Shortest {
	case ShortestSingle:
		return out + "shortestPath(" + inner.String() + ")"
	case ShortestAll:
		return out + "allShortestPaths(" + inner.String() + ")"
	}
	return out + inner.String()
}

// Pattern represents the comma-separated list of path patterns in a MATCH
// or CREATE clause.
type Pattern struct {
	Paths  []*PathPattern
	Pos    Position
	EndPos Position
}

func (*Pattern) astNode() {}

// String returns the comma-separated path patterns.
func (p *Pattern) String() string {
	parts := make([]string, len(p.Paths))
	for i, path := range p.Paths {
		parts[i] = path.String()
	}
	return strings.Join(parts, ", ")
}
