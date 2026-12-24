package ir

import (
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// argTagSeq generates monotonic [Argument] tags. Tags are stable for the
// lifetime of an Argument node and let physical builders thread the matching
// [exec.Argument] instance from an enclosing Apply-family operator down to
// the inner-side leaf.
var argTagSeq atomic.Uint32

// nextArgTag returns a fresh tag distinct from all previously issued tags
// across the lifetime of the process.
func nextArgTag() uint32 {
	return argTagSeq.Add(1)
}

// NextArgTag is the exported wrapper around [nextArgTag]. It is used by the
// outer cypher package's subquery evaluator (cypher/subquery_eval.go) when it
// needs to mint a fresh Argument tag while compiling an EXISTS / COUNT
// subquery's inner plan outside the regular IR-translator path.
func NextArgTag() uint32 { return nextArgTag() }

// LogicalPlan is the root interface implemented by every logical-plan operator.
// Children returns the operator's child plans in evaluation order (left to right
// for binary operators). Vars returns the set of variable names produced or
// consumed by this operator.
//
// Concurrency: plan trees are immutable after construction; concurrent reads
// are safe without external locking.
type LogicalPlan interface {
	// Children returns the direct children of this operator. Leaf operators
	// return nil. Unary operators return a single-element slice. Binary
	// operators return a two-element slice [left, right].
	Children() []LogicalPlan

	// Vars returns the variable names introduced or required by this operator.
	// The order is unspecified but deterministic for a given operator instance.
	Vars() []string
}

// ─────────────────────────────────────────────────────────────────────────────
// Direction enumerates relationship traversal directions.
// ─────────────────────────────────────────────────────────────────────────────

// Direction is the traversal direction for relationship expansion operators.
type Direction uint8

const (
	// DirectionOutgoing follows relationships in the outgoing direction (→).
	DirectionOutgoing Direction = iota
	// DirectionIncoming follows relationships in the incoming direction (←).
	DirectionIncoming
	// DirectionBoth follows relationships in either direction (—).
	DirectionBoth
)

// ─────────────────────────────────────────────────────────────────────────────
// Supporting value types
// ─────────────────────────────────────────────────────────────────────────────

// ProjectionItem is a named expression in a Projection operator.
type ProjectionItem struct {
	// Expr is the parsed AST for the expression, when available. Nil for
	// legacy or string-only callers. When non-nil, the executor evaluates it
	// via expr.Eval rather than falling back to a schema-key lookup.
	Expr ast.Expression
	// Name is the output variable name (the AS alias, or the expression's
	// canonical string representation when no alias is given).
	Name string
	// Expression is an opaque string representation of the expression.
	Expression string
	// Hidden marks a synthetic passthrough item added only so a downstream
	// Sort can resolve an ORDER BY reference to a pre-projection variable. It
	// is emitted into the row stream but MUST be excluded from the final
	// ProduceResults output columns (#1805).
	Hidden bool
}

// AggregateExpr is a named aggregate function in an EagerAggregation operator.
type AggregateExpr struct {
	// ArgumentExpr is the parsed AST for the aggregate argument, when available.
	// Non-nil when the argument is a non-trivial expression (property access,
	// function call, …); when nil, callers fall back to schema lookup keyed on
	// Argument or supply the constant Null. count(*) keeps ArgumentExpr == nil.
	ArgumentExpr ast.Expression
	// SecondArgExpr captures the second argument of two-arg aggregates
	// (percentileCont, percentileDisc). The value is constant across the
	// aggregation (it parameterises the factory, not the per-row Step) and
	// is evaluated once at physical-build time, typically from a parameter
	// or a literal.
	SecondArgExpr ast.Expression
	// OutputName is the variable name assigned to the aggregate result.
	OutputName string
	// Function is the aggregate function name (e.g. "count", "sum", "avg").
	Function string
	// Argument is the expression argument to the aggregate function. An empty
	// string corresponds to count(*).
	Argument string
	// Distinct indicates whether the DISTINCT qualifier is applied inside the
	// aggregate (e.g. count(DISTINCT n)).
	Distinct bool
}

// Bound is an optional inclusive bound used in range-scan operators. A nil
// pointer means the bound is absent (open-ended range).
type Bound struct {
	// Value is the opaque string representation of the bound expression.
	Value string
	// Inclusive reports whether the bound is inclusive (≤/≥) or exclusive (</>).
	Inclusive bool
}

// SortItem is a single ORDER BY term in a Sort or Top operator.
type SortItem struct {
	// Expr is the original AST expression for the sort key. It is carried
	// alongside Expression so the physical builder can compile an expression
	// evaluator for keys that are not directly present in the output schema
	// (e.g. ORDER BY n.age after RETURN n — n.age is not a projected column
	// but it can be derived by evaluating the expression against the row).
	// May be nil for sort items constructed without access to the AST.
	Expr ast.Expression
	// Expression is an opaque string representation of the sort key expression.
	Expression string
	// Descending indicates DESC ordering; false means ASC.
	Descending bool
}

// ─────────────────────────────────────────────────────────────────────────────
// Scan operators (leaf nodes)
// ─────────────────────────────────────────────────────────────────────────────

// Argument injects a set of variable bindings from an outer subplan into an
// inner subplan. It is the leaf node on the inner side of Apply-family operators.
type Argument struct {
	// Variables holds the variable names that are injected from the outer scope.
	Variables []string
	// Tag uniquely identifies this Argument node so the physical builder can
	// route the matching [exec.Argument] instance from an enclosing
	// [CorrelatedApply] or [OptionalApply]. Tags are assigned at construction
	// time and are stable for the lifetime of the node.
	Tag uint32
}

// NewArgument creates an Argument operator with the given injected variables
// and a freshly allocated [Argument.Tag].
func NewArgument(vars []string) *Argument {
	cp := make([]string, len(vars))
	copy(cp, vars)
	return &Argument{Variables: cp, Tag: nextArgTag()}
}

// NewArgumentWithTag creates an Argument operator with the given variables and
// an explicit tag. It is used by IR-building helpers that need the inner-side
// Argument to share a tag with an enclosing Apply-family operator.
func NewArgumentWithTag(vars []string, tag uint32) *Argument {
	cp := make([]string, len(vars))
	copy(cp, vars)
	return &Argument{Variables: cp, Tag: tag}
}

// Children implements LogicalPlan. Argument is a leaf; it returns nil.
func (a *Argument) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan.
func (a *Argument) Vars() []string { return a.Variables }

// ─────────────────────────────────────────────────────────────────────────────

// AllNodesScan scans every node in the graph and binds each to NodeVar.
type AllNodesScan struct {
	// NodeVar is the variable name bound to each scanned node.
	NodeVar string
}

// NewAllNodesScan creates an AllNodesScan operator.
func NewAllNodesScan(nodeVar string) *AllNodesScan {
	return &AllNodesScan{NodeVar: nodeVar}
}

// Children implements LogicalPlan. AllNodesScan is a leaf; it returns nil.
func (a *AllNodesScan) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan.
func (a *AllNodesScan) Vars() []string { return []string{a.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// NodeByLabelScan scans nodes that carry a specific label and binds each to
// NodeVar.
type NodeByLabelScan struct {
	// NodeVar is the variable name bound to each scanned node.
	NodeVar string
	// Label is the node label to filter on.
	Label string
}

// NewNodeByLabelScan creates a NodeByLabelScan operator.
func NewNodeByLabelScan(nodeVar, label string) *NodeByLabelScan {
	return &NodeByLabelScan{NodeVar: nodeVar, Label: label}
}

// Children implements LogicalPlan. NodeByLabelScan is a leaf; it returns nil.
func (n *NodeByLabelScan) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan.
func (n *NodeByLabelScan) Vars() []string { return []string{n.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// NodeByIndexSeek performs an exact-match index lookup and binds each matching
// node to NodeVar.
type NodeByIndexSeek struct {
	// NodeVar is the variable name bound to each matching node.
	NodeVar string
	// Label is the indexed node label.
	Label string
	// Property is the indexed property key.
	Property string
	// Value is the opaque string representation of the exact-match value.
	Value string
}

// NewNodeByIndexSeek creates a NodeByIndexSeek operator.
func NewNodeByIndexSeek(nodeVar, label, property, value string) *NodeByIndexSeek {
	return &NodeByIndexSeek{
		NodeVar:  nodeVar,
		Label:    label,
		Property: property,
		Value:    value,
	}
}

// Children implements LogicalPlan. NodeByIndexSeek is a leaf; it returns nil.
func (n *NodeByIndexSeek) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan.
func (n *NodeByIndexSeek) Vars() []string { return []string{n.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// NodeByIndexRangeScan performs a range-scan index lookup on a property and
// binds each matching node to NodeVar. Either Min or Max (or both) must be
// non-nil; a nil bound means the range is open on that end.
type NodeByIndexRangeScan struct {
	// Min is the lower bound (inclusive/exclusive) or nil for an open lower end.
	Min *Bound
	// Max is the upper bound (inclusive/exclusive) or nil for an open upper end.
	Max *Bound
	// NodeVar is the variable name bound to each matching node.
	NodeVar string
	// Label is the indexed node label.
	Label string
	// Property is the indexed property key.
	Property string
}

// NewNodeByIndexRangeScan creates a NodeByIndexRangeScan operator.
func NewNodeByIndexRangeScan(nodeVar, label, property string, lower, upper *Bound) *NodeByIndexRangeScan {
	return &NodeByIndexRangeScan{
		NodeVar:  nodeVar,
		Label:    label,
		Property: property,
		Min:      lower,
		Max:      upper,
	}
}

// Children implements LogicalPlan. NodeByIndexRangeScan is a leaf; it returns nil.
func (n *NodeByIndexRangeScan) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan.
func (n *NodeByIndexRangeScan) Vars() []string { return []string{n.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────
// Traversal operators
// ─────────────────────────────────────────────────────────────────────────────

// Expand performs a single-hop relationship expansion from an already-bound
// FromVar and introduces a RelVar (relationship) and ToVar (destination node).
type Expand struct {
	// Child is the subplan that produces FromVar.
	Child LogicalPlan
	// FromVar is the already-bound source node variable.
	FromVar string
	// RelVar is the variable name bound to the traversed relationship.
	RelVar string
	// ToVar is the variable name bound to the destination node.
	ToVar string
	// PathVar, when non-empty, is the named-path variable this Expand
	// step participates in. Set by applyPathVar for mixed paths
	// (Expand + VLE) so the physical builder can record this hop's
	// (src, edge, dst) triplet as a leading segment in the same
	// pathVarMeta entry the downstream VLE updates — closing the
	// "missing leading hop" path-reconstruction gap (Match6 [14]).
	PathVar string
	// RelTypes is the list of allowed relationship types. An empty slice means
	// any type is accepted.
	RelTypes []string
	// SiblingRelVars carries the names of relationship variables already bound
	// by earlier hops in the SAME MATCH pattern. The physical builder
	// translates each name to its schema column and passes the column set as
	// the Expand operator's relationship-isomorphism (cyphermorphism) guard,
	// so every anonymous or named relationship in one pattern maps to a
	// distinct edge per openCypher 9 §3.2.2.
	SiblingRelVars []string
	// Direction is the traversal direction relative to FromVar.
	Direction Direction
	// IntoVar names an ALREADY-BOUND destination variable this hop must land on —
	// the openCypher "expand into" case, which arises whenever a pattern closes a
	// cycle (`MATCH (a)-[:K]->(b)-[:K]->(a)`) or re-uses a bound endpoint.
	//
	// When set, ToVar carries the synthetic `__anon_N_to_<IntoVar>` name the
	// translator generates and an equality Selection sits above this node. IntoVar
	// records the same fact as a FIELD so the physical builder can act on it without
	// parsing that naming convention (#2206); the convention itself stays, because
	// lastSyntheticToFor threads the synthetic as the next hop's FromVar.
	//
	// Empty for every hop whose destination is fresh, which is the common case.
	IntoVar string
}

// NewExpand creates an Expand operator.
func NewExpand(fromVar, relVar string, relTypes []string, dir Direction, toVar string, child LogicalPlan) *Expand {
	rt := make([]string, len(relTypes))
	copy(rt, relTypes)
	return &Expand{
		FromVar:   fromVar,
		RelVar:    relVar,
		RelTypes:  rt,
		Direction: dir,
		ToVar:     toVar,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (e *Expand) Children() []LogicalPlan { return []LogicalPlan{e.Child} }

// Vars implements LogicalPlan.
func (e *Expand) Vars() []string { return []string{e.RelVar, e.ToVar} }

// ─────────────────────────────────────────────────────────────────────────────

// OptionalExpand performs a left-outer-join relationship expansion. When no
// relationship is found the row is kept with RelVar and ToVar bound to null.
type OptionalExpand struct {
	// Child is the subplan that produces FromVar.
	Child LogicalPlan
	// FromVar is the already-bound source node variable.
	FromVar string
	// RelVar is the variable name bound to the traversed relationship (or null).
	RelVar string
	// ToVar is the variable name bound to the destination node (or null).
	ToVar string
	// RelTypes is the list of allowed relationship types. An empty slice means
	// any type is accepted.
	RelTypes []string
	// Direction is the traversal direction relative to FromVar.
	Direction Direction
}

// NewOptionalExpand creates an OptionalExpand operator.
func NewOptionalExpand(fromVar, relVar string, relTypes []string, dir Direction, toVar string, child LogicalPlan) *OptionalExpand {
	rt := make([]string, len(relTypes))
	copy(rt, relTypes)
	return &OptionalExpand{
		FromVar:   fromVar,
		RelVar:    relVar,
		RelTypes:  rt,
		Direction: dir,
		ToVar:     toVar,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (o *OptionalExpand) Children() []LogicalPlan { return []LogicalPlan{o.Child} }

// Vars implements LogicalPlan.
func (o *OptionalExpand) Vars() []string { return []string{o.RelVar, o.ToVar} }

// ─────────────────────────────────────────────────────────────────────────────

// VarLengthExpand performs a variable-length path expansion between MinDepth and
// MaxDepth hops. A MaxDepth of zero means unbounded.
type VarLengthExpand struct {
	// Child is the subplan that produces FromVar.
	Child LogicalPlan
	// FromVar is the already-bound source node variable.
	FromVar string
	// RelVar is the variable name bound to the collected path relationships.
	RelVar string
	// ToVar is the variable name bound to the destination node.
	ToVar string
	// PathVar, when non-empty, is the named path variable (`p` in
	// `MATCH p=(a)-[*1..3]->(b)`). The physical builder allocates a schema slot
	// for it and emits a PathValue in that column.
	PathVar string
	// RelTypes is the list of allowed relationship types. An empty slice means
	// any type is accepted.
	RelTypes []string
	// ExcludedRelVars lists relationship-variable names already in scope
	// at the time this VLE step is reached whose bound edge must not be
	// traversed. Implements the openCypher no-repeated-relationships rule
	// across distinct rel patterns in the same MATCH (e.g. `MATCH ()-[r]
	// -() MATCH (n)-[*0..1]-()-[r]-()-[*0..1]-(m)` — the two VLE steps
	// must exclude r's edge). The physical builder resolves each name
	// against the current schema; unresolved names are silently dropped
	// (the variable is not yet bound).
	ExcludedRelVars []string
	// ListVar, when non-empty, is the variable of an earlier clause the pattern names
	// as this hop's relationships (`WITH [r1, r2] AS rs MATCH (a)-[rs*]->(b)`). The
	// only path the hop can match is the one its list spells, so the list is walked
	// and no other path is searched (rmp #3904).
	ListVar string
	// MinDepth is the minimum number of hops (inclusive, ≥1).
	MinDepth int
	// MaxDepth is the maximum number of hops (inclusive). Zero means unbounded.
	MaxDepth int
	// Direction is the traversal direction relative to FromVar.
	Direction Direction
	// BindsFrom is set, with ListVar only, when nothing binds FromVar below: the ends
	// of the list's first relationship are the only nodes the walk can start from, and
	// this node binds FromVar to them.
	BindsFrom bool
}

// NewVarLengthExpand creates a VarLengthExpand operator.
func NewVarLengthExpand(fromVar, relVar string, relTypes []string, dir Direction, toVar string, minDepth, maxDepth int, child LogicalPlan) *VarLengthExpand {
	rt := make([]string, len(relTypes))
	copy(rt, relTypes)
	return &VarLengthExpand{
		FromVar:   fromVar,
		RelVar:    relVar,
		RelTypes:  rt,
		Direction: dir,
		ToVar:     toVar,
		MinDepth:  minDepth,
		MaxDepth:  maxDepth,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (v *VarLengthExpand) Children() []LogicalPlan { return []LogicalPlan{v.Child} }

// Vars implements LogicalPlan.
func (v *VarLengthExpand) Vars() []string {
	if v.BindsFrom {
		return []string{v.FromVar, v.RelVar, v.ToVar}
	}
	return []string{v.RelVar, v.ToVar}
}

// ─────────────────────────────────────────────────────────────────────────────

// ShortestPath computes the shortest (fewest-hops) path, or — when All is true
// — every minimum-length path, between two already-bound endpoint node
// variables. It is the IR node for a named `MATCH p = shortestPath((a)-[*]-(b))`
// / `allShortestPaths(...)` binding (rmp #1692): the parser's pre-lex normaliser
// strips the wrapper keyword and stamps the kind onto the inner named
// [ast.PathPattern] (rmp #1690), and [translator.matchShortestPath] turns the
// stamped pattern into this node.
//
// Both endpoints are produced by Child (bound from an outer clause or scanned
// when unbound). The physical builder lowers this to an
// [github.com/FlavioCFOliveira/GoGraph/cypher/exec.ShortestPath] or
// [github.com/FlavioCFOliveira/GoGraph/cypher/exec.AllShortestPaths] operator,
// which emits the flat alternating path list the path variable's metadata
// hydrates into a per-instance-typed PathValue.
type ShortestPath struct {
	// Child is the subplan that produces FromVar and ToVar.
	Child LogicalPlan
	// FromVar / ToVar are the endpoint node variables, both produced by Child.
	FromVar string
	ToVar   string
	// PathVar is the named path variable bound to the resulting path. Always
	// non-empty (the parser only rewrites the named binding form).
	PathVar string
	// RelVar is the inner relationship variable name, or empty when the inner
	// relationship is anonymous. Bound as LIST<RELATIONSHIP> for the path.
	RelVar string
	// RelTypes is the inner relationship's accepted type set (OR semantics). An
	// empty slice means any type.
	RelTypes []string
	// MinDepth / MaxDepth bound the path length. MinDepth is 0 or 1 (enforced by
	// sema). MaxDepth uses math.MaxInt for "unbounded".
	MinDepth int
	MaxDepth int
	// All selects allShortestPaths (every minimum-length path) over
	// shortestPath (a single arbitrary minimum-length path).
	All bool
	// Optional reports whether the binding sits under OPTIONAL MATCH. When a
	// pair has no path: a non-optional binding eliminates the row; an optional
	// one keeps the row with the path variable bound to null.
	Optional bool
	// Direction is the inner relationship's traversal direction relative to
	// FromVar.
	Direction Direction
}

// NewShortestPath creates a ShortestPath IR node.
func NewShortestPath(all, optional bool, fromVar, toVar, pathVar, relVar string, relTypes []string, dir Direction, minDepth, maxDepth int, child LogicalPlan) *ShortestPath {
	rt := make([]string, len(relTypes))
	copy(rt, relTypes)
	return &ShortestPath{
		All:       all,
		Optional:  optional,
		FromVar:   fromVar,
		ToVar:     toVar,
		PathVar:   pathVar,
		RelVar:    relVar,
		RelTypes:  rt,
		Direction: dir,
		MinDepth:  minDepth,
		MaxDepth:  maxDepth,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (s *ShortestPath) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan. The path variable, and the relationship-list
// variable when named, are introduced by this node.
func (s *ShortestPath) Vars() []string {
	if s.RelVar != "" {
		return []string{s.PathVar, s.RelVar}
	}
	return []string{s.PathVar}
}

// ─────────────────────────────────────────────────────────────────────────────

// ProjectEndpoints projects the start and/or end nodes of a relationship
// variable that is already in scope.
type ProjectEndpoints struct {
	// Child is the subplan that produces RelVar.
	Child LogicalPlan
	// RelVar is the already-bound relationship variable.
	RelVar string
	// StartVar is the variable name bound to the start node (may be empty if
	// not needed).
	StartVar string
	// EndVar is the variable name bound to the end node (may be empty if not
	// needed).
	EndVar string
}

// NewProjectEndpoints creates a ProjectEndpoints operator.
func NewProjectEndpoints(relVar, startVar, endVar string, child LogicalPlan) *ProjectEndpoints {
	return &ProjectEndpoints{
		RelVar:   relVar,
		StartVar: startVar,
		EndVar:   endVar,
		Child:    child,
	}
}

// Children implements LogicalPlan.
func (p *ProjectEndpoints) Children() []LogicalPlan { return []LogicalPlan{p.Child} }

// Vars implements LogicalPlan.
func (p *ProjectEndpoints) Vars() []string {
	out := make([]string, 0, 2)
	if p.StartVar != "" {
		out = append(out, p.StartVar)
	}
	if p.EndVar != "" {
		out = append(out, p.EndVar)
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Named path
// ─────────────────────────────────────────────────────────────────────────────

// PathChainElement is one step in a named-path chain. The leading step has
// IsLeading=true and only NodeVar is meaningful; subsequent steps describe an
// alternating relationship+destination-node pair: the relationship's RelVar,
// RelTypes and Direction together with the destination NodeVar.
//
// Anonymous node and relationship variables are conveyed as empty strings;
// they are not user-projectable but are still required so that the physical
// builder can locate the matching schema slot emitted by the upstream Expand
// operator (which always allocates a slot, even for anonymous patterns).
type PathChainElement struct {
	// NodeVar is the variable name of the (destination) node for this step,
	// or "" when the node is anonymous.
	NodeVar string
	// RelVar is the variable name of the relationship leading into NodeVar,
	// or "" when the relationship is anonymous. Empty when IsLeading is true.
	RelVar string
	// RelTypes carries the relationship type filter declared in the pattern
	// (e.g. KNOWS in `-[:KNOWS]->`). Empty when IsLeading is true or when no
	// type was specified. Used as a fallback edge type when the live graph
	// lookup cannot resolve one.
	RelTypes []string
	// Direction is the traversal direction relative to the previous node
	// (PreviousNode → NodeVar). Meaningful only when IsLeading is false.
	Direction Direction
	// IsLeading is true for the first element of the chain (the source node
	// of the path).
	IsLeading bool
}

// NamedPath is a pure pass-through operator that records the structure of a
// named-path pattern (`p = (a)-[r]->(b)`). Its sole purpose is to convey the
// alternating node/rel chain from the IR translator down to the physical
// builder so the projection can reconstruct an [expr.PathValue] by reading
// the rows emitted by the underlying Expand operators.
//
// Concurrency: immutable after construction; safe for concurrent reads.
type NamedPath struct {
	// Child is the subplan that produces the chain's variables.
	Child LogicalPlan
	// PathName is the user-visible path variable name (e.g. "p").
	PathName string
	// Chain is the alternating node/rel description of the pattern, in
	// document order. The first entry has IsLeading=true.
	Chain []PathChainElement
	// Reversed says that Child walks the pattern from its last node to its first:
	// Chain describes that walk, and the path value lists its elements the other
	// way round, as the pattern is written.
	Reversed bool
}

// NewNamedPath constructs a NamedPath operator wrapping child. The chain is
// shallow-copied; element slices (RelTypes) are not deep-copied because
// callers always pass freshly-allocated slices.
func NewNamedPath(pathName string, chain []PathChainElement, child LogicalPlan) *NamedPath {
	c := make([]PathChainElement, len(chain))
	copy(c, chain)
	return &NamedPath{PathName: pathName, Chain: c, Child: child}
}

// Children implements LogicalPlan.
func (n *NamedPath) Children() []LogicalPlan { return []LogicalPlan{n.Child} }

// Vars implements LogicalPlan. The path variable is the only new name
// introduced by this operator.
func (n *NamedPath) Vars() []string { return []string{n.PathName} }

// ─────────────────────────────────────────────────────────────────────────────
// Filter and projection operators
// ─────────────────────────────────────────────────────────────────────────────

// Selection filters rows from its child using Predicate. It corresponds to a
// WHERE clause in the logical plan.
type Selection struct {
	// PredicateExpr is the parsed AST for the predicate, when available. Nil
	// for legacy or string-only callers. When non-nil, the executor evaluates
	// it via expr.Eval rather than the pass-through stub.
	PredicateExpr ast.Expression
	// Child is the subplan whose rows are filtered.
	Child LogicalPlan
	// Predicate is the opaque string representation of the filter expression.
	Predicate string
}

// NewSelection creates a Selection operator with a string-only predicate.
func NewSelection(predicate string, child LogicalPlan) *Selection {
	return &Selection{Predicate: predicate, Child: child}
}

// NewSelectionExpr creates a Selection with both the string predicate and its
// parsed AST. The executor uses PredicateExpr when non-nil, falling back to
// the pass-through stub otherwise.
func NewSelectionExpr(predicate string, predExpr ast.Expression, child LogicalPlan) *Selection {
	return &Selection{Predicate: predicate, PredicateExpr: predExpr, Child: child}
}

// Children implements LogicalPlan.
func (s *Selection) Children() []LogicalPlan {
	if s.Child == nil {
		return nil
	}
	return []LogicalPlan{s.Child}
}

// Vars implements LogicalPlan. Selection does not introduce new variables; it
// passes through the child's variables.
func (s *Selection) Vars() []string {
	if s.Child == nil {
		return nil
	}
	return s.Child.Vars()
}

// ─────────────────────────────────────────────────────────────────────────────

// Projection computes a set of named expressions (RETURN / WITH items) from its
// child's rows. Only the columns declared in Items are propagated downstream.
type Projection struct {
	// Child is the subplan whose rows are projected.
	Child LogicalPlan
	// Items is the ordered list of output columns.
	Items []ProjectionItem
}

// NewProjection creates a Projection operator.
func NewProjection(items []ProjectionItem, child LogicalPlan) *Projection {
	cp := make([]ProjectionItem, len(items))
	copy(cp, items)
	return &Projection{Items: cp, Child: child}
}

// Children implements LogicalPlan.
func (p *Projection) Children() []LogicalPlan { return []LogicalPlan{p.Child} }

// Vars implements LogicalPlan.
//
// A synthetic ORDER-BY key column is NOT a variable binding and is excluded:
// since #2662 a Hidden item may carry the key EXPRESSION rather than a
// pre-projection variable, so its Name is a property path such as `p.salary`,
// which no clause can name and which nothing downstream may bind. Leaving it in
// made `RETURN *` / `WITH *` re-project it as a real output column — the one
// place [translator.returnClause]'s Hidden filter cannot catch it, because the
// wildcard synthesises a fresh, non-hidden item from the name.
//
// The ENTITY passthrough — a Hidden item whose Expr is a bare variable (#1805) —
// is deliberately still reported. That name IS a binding, every consumer of Vars
// has always seen it, and narrowing it here would change what liveOutputVars and
// the logical-plan rendering see for reasons unrelated to the key column.
func (p *Projection) Vars() []string {
	out := make([]string, 0, len(p.Items))
	for _, it := range p.Items {
		if it.Hidden {
			if _, isVar := it.Expr.(*ast.Variable); !isVar {
				continue
			}
		}
		out = append(out, it.Name)
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────

// EagerAggregation groups rows from its child by GroupBy keys and computes
// aggregate functions over each group.
type EagerAggregation struct {
	// Child is the subplan whose rows are aggregated.
	Child LogicalPlan
	// GroupBy is the ordered list of grouping key variable names.
	GroupBy []string
	// GroupByExprs holds the parsed AST expression for each grouping key, in
	// the same order as GroupBy. Entries may be nil for legacy callers that
	// only supplied string keys; non-nil entries enable property-access and
	// complex expression evaluation at execution time.
	GroupByExprs []ast.Expression
	// Aggregates is the list of aggregate expressions computed per group.
	Aggregates []AggregateExpr
}

// NewEagerAggregation creates an EagerAggregation operator.
func NewEagerAggregation(groupBy []string, aggregates []AggregateExpr, child LogicalPlan) *EagerAggregation {
	gb := make([]string, len(groupBy))
	copy(gb, groupBy)
	agg := make([]AggregateExpr, len(aggregates))
	copy(agg, aggregates)
	return &EagerAggregation{GroupBy: gb, Aggregates: agg, Child: child}
}

// NewEagerAggregationWithExprs creates an EagerAggregation operator with parsed
// AST expressions for the grouping keys. groupBy and groupByExprs must have the
// same length; entries in groupByExprs may be nil (the executor falls back to a
// schema lookup keyed on the corresponding groupBy string in that case).
func NewEagerAggregationWithExprs(
	groupBy []string,
	groupByExprs []ast.Expression,
	aggregates []AggregateExpr,
	child LogicalPlan,
) *EagerAggregation {
	gb := make([]string, len(groupBy))
	copy(gb, groupBy)
	exprs := make([]ast.Expression, len(groupByExprs))
	copy(exprs, groupByExprs)
	agg := make([]AggregateExpr, len(aggregates))
	copy(agg, aggregates)
	return &EagerAggregation{GroupBy: gb, GroupByExprs: exprs, Aggregates: agg, Child: child}
}

// Children implements LogicalPlan.
func (e *EagerAggregation) Children() []LogicalPlan { return []LogicalPlan{e.Child} }

// Vars implements LogicalPlan. The output variables are the grouping keys
// followed by the aggregate output names.
func (e *EagerAggregation) Vars() []string {
	out := make([]string, 0, len(e.GroupBy)+len(e.Aggregates))
	out = append(out, e.GroupBy...)
	for _, a := range e.Aggregates {
		out = append(out, a.OutputName)
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────

// Sort orders rows from its child according to SortItems.
type Sort struct {
	// Child is the subplan whose rows are sorted.
	Child LogicalPlan
	// SortItems is the ordered list of sort keys.
	SortItems []SortItem
}

// NewSort creates a Sort operator.
func NewSort(items []SortItem, child LogicalPlan) *Sort {
	cp := make([]SortItem, len(items))
	copy(cp, items)
	return &Sort{SortItems: cp, Child: child}
}

// Children implements LogicalPlan.
func (s *Sort) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan. Sort does not introduce new variables.
func (s *Sort) Vars() []string { return s.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// Top is a fused ORDER BY … LIMIT operator that sorts and truncates in a single
// pass, avoiding the need to materialise the full sorted result.
//
// # The fused bound
//
// Top retains Offset+Limit rows, not Limit rows. ORDER BY … SKIP s LIMIT k plans
// as Skip(s) over Top(s+k) — Neo4j's shape
// (LogicalPlanProducer.planSkipAndLimit), which keeps EXPLAIN showing both
// operators while the bounded operator does the work. A plan with no SKIP simply
// has Offset == 0 and OffsetExpr == nil.
//
// Offset is resolved BEFORE Limit at physical-build time, matching the order in
// which the unfused Skip-below-Limit shape resolves them, so a query whose SKIP
// and LIMIT are both ill-typed reports the same one of the two either way.
type Top struct {
	// Child is the subplan whose rows are sorted and truncated.
	Child LogicalPlan
	// SortItems is the ordered list of sort keys.
	SortItems []SortItem
	// LimitExpr is the parsed AST for the LIMIT expression when it is not a
	// literal integer (typically a parameter reference like $limit). Nil when
	// Limit is the authoritative value. It follows the same deferred-resolution
	// contract as [Limit.CountExpr], and carrying it here is what lets a
	// PARAMETERISED limit reach the fused operator: StripLiterals clears the
	// hoistable flag at SKIP/LIMIT, so LIMIT 10/20/30 are three plan-cache
	// entries while LIMIT $m is one — the cache-friendly spelling must not be
	// the one that loses the fusion.
	LimitExpr ast.Expression
	// OffsetExpr is the parsed AST for the SKIP expression when it is not a
	// literal integer. Nil when Offset is the authoritative value.
	OffsetExpr ast.Expression
	// Limit is the maximum number of rows to produce AFTER the offset. Ignored
	// when LimitExpr is non-nil.
	Limit int64
	// Offset is the number of leading ordered rows the Skip above this operator
	// will discard, included in the bound so those rows are retained. Ignored
	// when OffsetExpr is non-nil.
	Offset int64
}

// TopBound carries the fused pagination bound for [NewTopWithBound]. Exactly one
// of Limit/LimitExpr and one of Offset/OffsetExpr is authoritative, the
// expression form taking precedence when non-nil.
type TopBound struct {
	LimitExpr  ast.Expression
	OffsetExpr ast.Expression
	Limit      int64
	Offset     int64
}

// NewTop creates a Top operator with a literal limit and no offset.
func NewTop(items []SortItem, limit int64, child LogicalPlan) *Top {
	return NewTopWithBound(items, TopBound{Limit: limit}, child)
}

// NewTopWithBound creates a Top operator with the given fused pagination bound.
func NewTopWithBound(items []SortItem, b TopBound, child LogicalPlan) *Top {
	cp := make([]SortItem, len(items))
	copy(cp, items)
	return &Top{
		SortItems:  cp,
		LimitExpr:  b.LimitExpr,
		OffsetExpr: b.OffsetExpr,
		Limit:      b.Limit,
		Offset:     b.Offset,
		Child:      child,
	}
}

// Children implements LogicalPlan.
func (t *Top) Children() []LogicalPlan { return []LogicalPlan{t.Child} }

// Vars implements LogicalPlan. Top does not introduce new variables.
func (t *Top) Vars() []string { return t.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// Limit truncates the row stream from its child to at most Count rows.
// When CountExpr is non-nil it overrides Count and the limit is evaluated
// at physical-build time against the query parameters; this defers
// parameter resolution so the same cached plan works across calls with
// different parameter values.
type Limit struct {
	// CountExpr is the parsed AST for the LIMIT expression when it is
	// not a literal integer (typically a parameter reference like
	// $limit). Nil when Count is the authoritative value.
	CountExpr ast.Expression
	// Child is the subplan whose output is truncated.
	Child LogicalPlan
	// Count is the maximum number of rows to pass through. Ignored when
	// CountExpr is non-nil.
	Count int64
}

// NewLimit creates a Limit operator with a literal count.
func NewLimit(count int64, child LogicalPlan) *Limit {
	return &Limit{Count: count, Child: child}
}

// NewLimitExpr creates a Limit operator whose count is resolved at
// physical-build time from the given AST expression. countExpr must be a
// parameter reference or another expression whose evaluation yields an
// integer.
func NewLimitExpr(countExpr ast.Expression, child LogicalPlan) *Limit {
	return &Limit{CountExpr: countExpr, Child: child}
}

// Children implements LogicalPlan.
func (l *Limit) Children() []LogicalPlan { return []LogicalPlan{l.Child} }

// Vars implements LogicalPlan. Limit does not introduce new variables.
func (l *Limit) Vars() []string { return l.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// Skip discards the first Count rows from its child's output. See [Limit]
// for the CountExpr deferred-resolution contract.
type Skip struct {
	// CountExpr is the parsed AST for the SKIP expression when it is
	// not a literal integer. Nil when Count is the authoritative value.
	CountExpr ast.Expression
	// Child is the subplan whose leading rows are discarded.
	Child LogicalPlan
	// Count is the number of leading rows to skip. Ignored when
	// CountExpr is non-nil.
	Count int64
}

// NewSkip creates a Skip operator with a literal count.
func NewSkip(count int64, child LogicalPlan) *Skip {
	return &Skip{Count: count, Child: child}
}

// NewSkipExpr creates a Skip operator whose count is resolved at
// physical-build time from the given AST expression.
func NewSkipExpr(countExpr ast.Expression, child LogicalPlan) *Skip {
	return &Skip{CountExpr: countExpr, Child: child}
}

// Children implements LogicalPlan.
func (s *Skip) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan. Skip does not introduce new variables.
func (s *Skip) Vars() []string { return s.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// Distinct removes duplicate rows from its child's output. Rows are equal when
// all column values are equal.
type Distinct struct {
	// Child is the subplan whose duplicate rows are removed.
	Child LogicalPlan
}

// NewDistinct creates a Distinct operator.
func NewDistinct(child LogicalPlan) *Distinct {
	return &Distinct{Child: child}
}

// Children implements LogicalPlan.
func (d *Distinct) Children() []LogicalPlan { return []LogicalPlan{d.Child} }

// Vars implements LogicalPlan. Distinct does not introduce new variables.
func (d *Distinct) Vars() []string { return d.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────
// Set operators
// ─────────────────────────────────────────────────────────────────────────────

// Union computes the set union of two row streams, eliminating duplicates.
// The left and right children must produce the same column schema.
type Union struct {
	// Left is the first input subplan.
	Left LogicalPlan
	// Right is the second input subplan.
	Right LogicalPlan
}

// NewUnion creates a Union operator.
func NewUnion(left, right LogicalPlan) *Union {
	return &Union{Left: left, Right: right}
}

// Children implements LogicalPlan. Returns [Left, Right].
func (u *Union) Children() []LogicalPlan { return []LogicalPlan{u.Left, u.Right} }

// Vars implements LogicalPlan. Returns the left child's variables (both sides
// must produce the same schema).
func (u *Union) Vars() []string { return u.Left.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// UnionAll computes the multiset union (bag union) of two row streams without
// duplicate elimination.
type UnionAll struct {
	// Left is the first input subplan.
	Left LogicalPlan
	// Right is the second input subplan.
	Right LogicalPlan
}

// NewUnionAll creates a UnionAll operator.
func NewUnionAll(left, right LogicalPlan) *UnionAll {
	return &UnionAll{Left: left, Right: right}
}

// Children implements LogicalPlan. Returns [Left, Right].
func (u *UnionAll) Children() []LogicalPlan { return []LogicalPlan{u.Left, u.Right} }

// Vars implements LogicalPlan.
func (u *UnionAll) Vars() []string { return u.Left.Vars() }

// ─────────────────────────────────────────────────────────────────────────────
// Apply-family operators
// ─────────────────────────────────────────────────────────────────────────────

// Apply is a correlated join: for each row produced by Outer, Inner is
// evaluated with the outer bindings injected (via an Argument leaf). The
// combined row is emitted only when Inner produces at least one result row.
type Apply struct {
	// Outer is the driving (left) subplan.
	Outer LogicalPlan
	// Inner is the correlated (right) subplan.
	Inner LogicalPlan
	// Disjoint, when non-nil, names relationship variables of the two arms that
	// must bind different relationships: the arms are comma-separated paths of
	// one MATCH, and neither arm sees the other's columns (rmp #3778). Whatever
	// builds the join must apply it to the combined row.
	Disjoint *RelDisjoint
}

// RelDisjoint requires every relationship bound by a variable of Outer to differ
// from every relationship bound by a variable of Inner. A variable-length
// variable binds all the relationships of its list; a null binds none.
//
// A RelDisjoint is immutable once its plan is built and safe for concurrent
// reads.
type RelDisjoint struct {
	Outer, Inner []string
}

// unionVars returns the distinct variables of plans, in order. It descends a chain of
// applies with one set, so that it is linear in the variables: a set for each level of
// the chain made one call quadratic, and the rendering of a plan cubic (rmp #3985).
func unionVars(plans ...LogicalPlan) []string {
	u := varUnion{seen: make(map[string]struct{})}
	for _, p := range plans {
		u.addPlan(p)
	}
	return u.names
}

type varUnion struct {
	seen  map[string]struct{}
	names []string
}

func (u *varUnion) add(names ...string) {
	for _, name := range names {
		if _, ok := u.seen[name]; !ok {
			u.seen[name] = struct{}{}
			u.names = append(u.names, name)
		}
	}
}

// addPlan adds the variables p exposes ([LogicalPlan.Vars]).
func (u *varUnion) addPlan(p LogicalPlan) {
	switch n := p.(type) {
	case *Apply:
		u.addPlan(n.Outer)
		u.addPlan(n.Inner)
	case *CorrelatedApply:
		u.addPlan(n.Outer)
		u.addPlan(n.Inner)
	case *OptionalApply:
		u.addPlan(n.Outer)
		u.addPlan(n.Inner)
	case *RollUpApply:
		if n.Outer != nil {
			u.addPlan(n.Outer)
		}
		u.add(n.CollectVar)
	case *Selection:
		if n.Child != nil {
			u.addPlan(n.Child)
		}
	case *Eager:
		u.addPlan(n.Child)
	case *EntityCheck:
		u.addPlan(n.Child)
	case *SemiApply:
		u.addPlan(n.Outer)
	case *AntiSemiApply:
		u.addPlan(n.Outer)
	default:
		u.add(p.Vars()...)
	}
}

// NewApply creates an Apply operator.
func NewApply(outer, inner LogicalPlan) *Apply {
	return &Apply{Outer: outer, Inner: inner}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (a *Apply) Children() []LogicalPlan { return []LogicalPlan{a.Outer, a.Inner} }

// Vars implements LogicalPlan.
func (a *Apply) Vars() []string { return unionVars(a.Outer, a.Inner) }

// ─────────────────────────────────────────────────────────────────────────────

// CorrelatedApply is a dependent join in which the inner subplan starts with
// an [Argument] leaf re-emitting the outer row. Unlike [Apply], the physical
// executor for CorrelatedApply forwards the inner row verbatim and does not
// concatenate it with the outer row — the outer columns are already present
// in the inner row's leading positions.
//
// CorrelatedApply is used for multi-pattern MATCH where subsequent patterns
// share at least one variable with a previously bound pattern: the shared
// variable acts as a join key implicit in the dataflow.
type CorrelatedApply struct {
	// Outer is the driving (left) subplan.
	Outer LogicalPlan
	// Inner is the correlated (right) subplan; its leftmost leaf must be an
	// [Argument] whose Tag equals [CorrelatedApply.ArgTag].
	Inner LogicalPlan
	// ArgTag is the tag shared with the inner-side Argument leaf so that the
	// physical builder can route the matching exec.Argument instance.
	ArgTag uint32
}

// NewCorrelatedApply creates a CorrelatedApply operator with a freshly issued
// [Argument] tag. The caller is responsible for placing an [Argument] node
// carrying the same tag at the leftmost leaf of inner.
func NewCorrelatedApply(outer, inner LogicalPlan) *CorrelatedApply {
	return &CorrelatedApply{Outer: outer, Inner: inner, ArgTag: nextArgTag()}
}

// NewCorrelatedApplyWithTag creates a CorrelatedApply with an explicit tag.
// Use when constructing the IR top-down and threading the tag into the inner
// subplan's Argument leaf at the same time.
func NewCorrelatedApplyWithTag(outer, inner LogicalPlan, tag uint32) *CorrelatedApply {
	return &CorrelatedApply{Outer: outer, Inner: inner, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (c *CorrelatedApply) Children() []LogicalPlan { return []LogicalPlan{c.Outer, c.Inner} }

// Vars implements LogicalPlan. The outer variables come first; inner variables
// not already present are appended.
func (c *CorrelatedApply) Vars() []string { return unionVars(c.Outer, c.Inner) }

// Foreach is the FOREACH updating clause: for each element of a list, bind the
// loop variable and run the body's updating clauses as side-effects, without
// changing the surrounding query's row cardinality.
//
// Inner is a correlated sub-plan whose leftmost leaf is an [Argument] carrying
// ArgTag: Argument(outer vars) → Unwind(list AS loopVar) → body updating
// clauses. The [exec.Foreach] operator seeds the Argument with each outer row,
// drains the inner sub-plan (applying its writes for every list element), then
// emits the outer row unchanged. The loop variable and any variables the body
// introduces are scoped to the body and are NOT visible after FOREACH — hence
// Vars reports only the outer variables.
type Foreach struct {
	// Outer is the driving (left) subplan.
	Outer LogicalPlan
	// Inner is the correlated body sub-plan; its leftmost leaf must be an
	// [Argument] whose Tag equals ArgTag.
	Inner LogicalPlan
	// ArgTag is shared with the inner Argument leaf so the physical builder can
	// route the matching exec.Argument instance.
	ArgTag uint32
}

// NewForeach creates a Foreach operator with an explicit Argument tag (the
// caller threads the same tag into the inner sub-plan's Argument leaf).
func NewForeach(outer, inner LogicalPlan, argTag uint32) *Foreach {
	return &Foreach{Outer: outer, Inner: inner, ArgTag: argTag}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (f *Foreach) Children() []LogicalPlan { return []LogicalPlan{f.Outer, f.Inner} }

// Vars implements LogicalPlan. FOREACH introduces no variable visible after it;
// downstream sees exactly the outer variables. When FOREACH is the leading
// clause of a query its Outer is nil (there is no preceding pipeline), so it
// exposes no variables — the nil guard prevents a nil-pointer panic when a
// following clause (e.g. CREATE, RETURN, a second FOREACH) collects variables.
func (f *Foreach) Vars() []string {
	if f.Outer == nil {
		return nil
	}
	return f.Outer.Vars()
}

// ─────────────────────────────────────────────────────────────────────────────

// OptionalApply is the left-outer variant of [CorrelatedApply]. When the inner
// subplan produces zero rows for an outer row, the physical executor emits a
// single NULL-extended row consisting of the outer columns followed by NULL
// placeholders for every column the inner pipeline would have introduced.
//
// OptionalApply is used for OPTIONAL MATCH when a non-empty driving subplan
// already provides the outer bindings (e.g. a preceding MATCH clause).
type OptionalApply struct {
	// Outer is the driving (left) subplan.
	Outer LogicalPlan
	// Inner is the optional correlated subplan.
	Inner LogicalPlan
	// ArgTag is the tag shared with the inner-side Argument leaf.
	ArgTag uint32
}

// NewOptionalApply creates an OptionalApply operator with a freshly issued
// [Argument] tag.
func NewOptionalApply(outer, inner LogicalPlan) *OptionalApply {
	return &OptionalApply{Outer: outer, Inner: inner, ArgTag: nextArgTag()}
}

// NewOptionalApplyWithTag creates an OptionalApply with an explicit tag.
func NewOptionalApplyWithTag(outer, inner LogicalPlan, tag uint32) *OptionalApply {
	return &OptionalApply{Outer: outer, Inner: inner, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (o *OptionalApply) Children() []LogicalPlan { return []LogicalPlan{o.Outer, o.Inner} }

// Vars implements LogicalPlan. The outer variables come first; inner variables
// not already present are appended.
func (o *OptionalApply) Vars() []string { return unionVars(o.Outer, o.Inner) }

// ─────────────────────────────────────────────────────────────────────────────

// SemiApply implements an EXISTS-style filter: outer rows are kept only when
// Inner produces at least one result row for the given outer bindings. The
// inner variables are not propagated to the output.
type SemiApply struct {
	// Outer is the driving subplan.
	Outer LogicalPlan
	// Inner is the correlated existence-check subplan; its leftmost leaf must
	// be an [Argument] whose Tag equals [SemiApply.ArgTag].
	Inner LogicalPlan
	// ArgTag is the tag shared with the inner-side Argument leaf so that the
	// physical builder can route the matching exec.Argument instance.
	ArgTag uint32
}

// NewSemiApply creates a SemiApply operator with a freshly issued [Argument]
// tag. The caller is responsible for placing an [Argument] node carrying the
// same tag at the leftmost leaf of inner.
func NewSemiApply(outer, inner LogicalPlan) *SemiApply {
	return &SemiApply{Outer: outer, Inner: inner, ArgTag: nextArgTag()}
}

// NewSemiApplyWithTag creates a SemiApply with an explicit tag. Use when
// constructing the IR top-down and threading the tag into the inner subplan's
// Argument leaf at the same time.
func NewSemiApplyWithTag(outer, inner LogicalPlan, tag uint32) *SemiApply {
	return &SemiApply{Outer: outer, Inner: inner, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (s *SemiApply) Children() []LogicalPlan { return []LogicalPlan{s.Outer, s.Inner} }

// Vars implements LogicalPlan. Only outer variables are visible downstream.
func (s *SemiApply) Vars() []string { return s.Outer.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// AntiSemiApply implements a NOT EXISTS-style filter: outer rows are kept only
// when Inner produces zero result rows for the given outer bindings.
type AntiSemiApply struct {
	// Outer is the driving subplan.
	Outer LogicalPlan
	// Inner is the correlated non-existence-check subplan; its leftmost leaf
	// must be an [Argument] whose Tag equals [AntiSemiApply.ArgTag].
	Inner LogicalPlan
	// ArgTag is the tag shared with the inner-side Argument leaf so that the
	// physical builder can route the matching exec.Argument instance.
	ArgTag uint32
}

// NewAntiSemiApply creates an AntiSemiApply operator with a freshly issued
// [Argument] tag.
func NewAntiSemiApply(outer, inner LogicalPlan) *AntiSemiApply {
	return &AntiSemiApply{Outer: outer, Inner: inner, ArgTag: nextArgTag()}
}

// NewAntiSemiApplyWithTag creates an AntiSemiApply with an explicit tag.
func NewAntiSemiApplyWithTag(outer, inner LogicalPlan, tag uint32) *AntiSemiApply {
	return &AntiSemiApply{Outer: outer, Inner: inner, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (a *AntiSemiApply) Children() []LogicalPlan { return []LogicalPlan{a.Outer, a.Inner} }

// Vars implements LogicalPlan. Only outer variables are visible downstream.
func (a *AntiSemiApply) Vars() []string { return a.Outer.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// SubqueryExists is a self-contained IR container for an EXISTS { … } subquery
// that appears inside an arbitrary expression (e.g. nested in a BinaryOp, a
// CASE branch, or a RETURN projection item). The node holds the inner logical
// plan plus the variables the subquery correlates from its lexical outer
// scope; the expression evaluator drives the inner plan per outer row at
// evaluation time and yields a BoolValue per openCypher semantics:
//
//   - true when the inner plan produces at least one row for the seeded
//     correlation bindings;
//   - false when the inner plan produces zero rows.
//
// Unlike [SemiApply], which is a top-level plan operator that filters its
// outer pipeline by row-count, SubqueryExists is an expression-embedded form
// used wherever an EXISTS { … } occurs as a sub-expression. The two paths are
// complementary: the IR translator emits [SemiApply] whenever an EXISTS is the
// entire WHERE predicate (so the existence check can short-circuit at the
// plan level), and emits SubqueryExists for every other occurrence.
//
// SubqueryExists is a logical-plan node only by virtue of holding an Inner
// plan tree; it is not itself wired into the operator pipeline. The physical
// builder reaches it through the expression evaluator, not through
// [buildOperator].
type SubqueryExists struct {
	// Inner is the subplan whose row-count drives the existence check. Its
	// leftmost leaf must be an [Argument] whose Tag equals
	// [SubqueryExists.ArgTag].
	Inner LogicalPlan
	// CorrelationVars is the snapshot of outer-scope variable names that the
	// inner plan may reference at evaluation time. The expression evaluator
	// projects the outer row onto these names before seeding the Argument.
	CorrelationVars []string
	// ArgTag is the tag shared with the inner-side Argument leaf so the
	// physical builder routes the matching exec.Argument instance per outer
	// row.
	ArgTag uint32
}

// NewSubqueryExists creates a SubqueryExists node with a freshly issued
// [Argument] tag. The caller is responsible for placing an [Argument] node
// carrying the same tag at the leftmost leaf of inner.
func NewSubqueryExists(inner LogicalPlan, correlationVars []string) *SubqueryExists {
	cp := make([]string, len(correlationVars))
	copy(cp, correlationVars)
	return &SubqueryExists{Inner: inner, CorrelationVars: cp, ArgTag: nextArgTag()}
}

// NewSubqueryExistsWithTag creates a SubqueryExists with an explicit tag.
func NewSubqueryExistsWithTag(inner LogicalPlan, correlationVars []string, tag uint32) *SubqueryExists {
	cp := make([]string, len(correlationVars))
	copy(cp, correlationVars)
	return &SubqueryExists{Inner: inner, CorrelationVars: cp, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Inner].
func (s *SubqueryExists) Children() []LogicalPlan { return []LogicalPlan{s.Inner} }

// Vars implements LogicalPlan. SubqueryExists itself introduces no new
// variables in the outer scope: it yields a boolean value at evaluation time.
func (s *SubqueryExists) Vars() []string { return nil }

// ─────────────────────────────────────────────────────────────────────────────

// SubqueryCount is the COUNT { … } counterpart of [SubqueryExists]. The
// expression evaluator drives the inner plan per outer row and yields an
// IntegerValue equal to the exact number of rows the inner plan produced for
// the seeded correlation bindings (0 when the inner plan is empty).
//
// SubqueryCount is a logical-plan node only by virtue of holding an Inner
// plan tree; it is not itself wired into the operator pipeline.
type SubqueryCount struct {
	// Inner is the subplan whose row-count is reported by the count.
	Inner LogicalPlan
	// CorrelationVars is the snapshot of outer-scope variable names visible
	// inside the subquery.
	CorrelationVars []string
	// ArgTag is the tag shared with the inner-side Argument leaf.
	ArgTag uint32
}

// NewSubqueryCount creates a SubqueryCount node with a freshly issued
// [Argument] tag.
func NewSubqueryCount(inner LogicalPlan, correlationVars []string) *SubqueryCount {
	cp := make([]string, len(correlationVars))
	copy(cp, correlationVars)
	return &SubqueryCount{Inner: inner, CorrelationVars: cp, ArgTag: nextArgTag()}
}

// NewSubqueryCountWithTag creates a SubqueryCount with an explicit tag.
func NewSubqueryCountWithTag(inner LogicalPlan, correlationVars []string, tag uint32) *SubqueryCount {
	cp := make([]string, len(correlationVars))
	copy(cp, correlationVars)
	return &SubqueryCount{Inner: inner, CorrelationVars: cp, ArgTag: tag}
}

// Children implements LogicalPlan. Returns [Inner].
func (s *SubqueryCount) Children() []LogicalPlan { return []LogicalPlan{s.Inner} }

// Vars implements LogicalPlan. SubqueryCount itself introduces no new
// variables in the outer scope: it yields an integer value at evaluation time.
func (s *SubqueryCount) Vars() []string { return nil }

// ─────────────────────────────────────────────────────────────────────────────

// RollUpApply evaluates Inner for each outer row and collects all Inner result
// rows into a list, which is bound to CollectVar in the output row.
type RollUpApply struct {
	// Outer is the driving subplan. It is nil when the comprehension sits in
	// the leading clause of a query (`RETURN [(a)-->(b) | b]`): there is no
	// preceding pipeline, and the physical builder drives the comprehension
	// from a single empty row.
	Outer LogicalPlan
	// Inner is the correlated subplan whose results are collected.
	Inner LogicalPlan
	// CollectVar is the variable name bound to the collected list.
	CollectVar string
	// ArgTag identifies the [Argument] leaf that anchors the Inner
	// subplan. The physical builder pre-allocates the matching
	// exec.Argument under this tag so RollUpApply's loop can seed it
	// with each outer row before re-initialising Inner.
	ArgTag uint32
}

// NewRollUpApply creates a RollUpApply operator. The Inner subplan's
// Argument leaf must carry the same ArgTag so the build pipeline can
// route the exec.Argument instance.
func NewRollUpApply(outer, inner LogicalPlan, collectVar string) *RollUpApply {
	return &RollUpApply{Outer: outer, Inner: inner, CollectVar: collectVar, ArgTag: nextArgTag()}
}

// Children implements LogicalPlan. Returns [Outer, Inner].
func (r *RollUpApply) Children() []LogicalPlan { return []LogicalPlan{r.Outer, r.Inner} }

// Vars implements LogicalPlan. It returns the outer variables followed by
// CollectVar; with a nil Outer (a leading-clause comprehension) it returns
// CollectVar alone.
func (r *RollUpApply) Vars() []string {
	if r.Outer == nil {
		return []string{r.CollectVar}
	}
	return append(unionVars(r.Outer), r.CollectVar)
}

// CallSubquery is the CALL { … } inline subquery clause (rmp #2046): for each
// outer row it runs Inner seeded with that row.
//
// A returning subquery (Unit false) emits outer || inner for every row Inner
// produces, so an outer row for which Inner produces nothing is dropped; the
// columns it appends are Columns, in order. A unit subquery (Unit true) drains
// Inner for its side effects and emits the outer row unchanged, so it never
// changes the row count.
//
// Inner is one branch, or the left-associative [Union] / [UnionAll] fold of
// the branches of a UNION body. Every branch is rooted at its own [Argument]
// leaf, whose tag is the branch's entry in ArgTags (document order), and a
// returning branch ends in a [ProduceResults] naming its columns. A branch
// sees an outer variable only through its importing WITH: a branch without
// one starts with an item-less [Projection] over its Argument, which hides the
// whole outer row from it.
type CallSubquery struct {
	// Outer is the driving subplan. It is nil when CALL is the leading clause
	// of a query; the physical builder then drives Inner from a single empty
	// row.
	Outer LogicalPlan
	// Inner is the body; see the type comment for its shape.
	Inner LogicalPlan
	// ArgTags holds the Argument tag of every branch of Inner, in document
	// order.
	ArgTags []uint32
	// Columns names the columns a returning subquery appends to the outer row.
	// It is nil for a unit subquery.
	Columns []string
	// Unit reports that the body has no RETURN.
	Unit bool
	// InTransactions reports `CALL { … } IN TRANSACTIONS` (rmp #3201): the
	// engine drives Inner over batches of outer rows, one transaction per batch.
	InTransactions bool
	// BatchSize is the literal `OF n ROWS` value, or zero when BatchSizeExpr is
	// set or the clause has no OF part (the engine's default then applies).
	BatchSize int64
	// BatchSizeExpr is the `OF $n ROWS` parameter expression; nil otherwise.
	BatchSizeExpr ast.Expression
}

// FindInTransactions returns the `CALL { … } IN TRANSACTIONS` node of plan, or
// nil when plan has none. The parser admits at most one per statement.
func FindInTransactions(plan LogicalPlan) *CallSubquery {
	if plan == nil {
		return nil
	}
	if c, ok := plan.(*CallSubquery); ok && c.InTransactions {
		return c
	}
	for _, ch := range plan.Children() {
		if c := FindInTransactions(ch); c != nil {
			return c
		}
	}
	return nil
}

// NewCallSubquery creates a CallSubquery operator.
func NewCallSubquery(outer, inner LogicalPlan, argTags []uint32, columns []string, unit bool) *CallSubquery {
	return &CallSubquery{
		Outer:   outer,
		Inner:   inner,
		ArgTags: append([]uint32(nil), argTags...),
		Columns: append([]string(nil), columns...),
		Unit:    unit,
	}
}

// Children implements LogicalPlan. It returns [Outer, Inner], or [Inner] alone
// when CALL is the leading clause.
func (c *CallSubquery) Children() []LogicalPlan {
	if c.Outer == nil {
		return []LogicalPlan{c.Inner}
	}
	return []LogicalPlan{c.Outer, c.Inner}
}

// Vars implements LogicalPlan. The outer variables come first, followed by the
// returned Columns; the body's own bindings are private to it.
func (c *CallSubquery) Vars() []string {
	var out []string
	seen := make(map[string]struct{})
	if c.Outer != nil {
		for _, v := range c.Outer.Vars() {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	for _, v := range c.Columns {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Pipeline operators
// ─────────────────────────────────────────────────────────────────────────────

// Eager forces full materialisation of its child's output before producing any
// rows. It acts as a pipeline-breaking barrier to ensure write-read isolation
// in queries that both read and write the graph.
type Eager struct {
	// Child is the subplan to materialise.
	Child LogicalPlan
}

// NewEager creates an Eager operator.
func NewEager(child LogicalPlan) *Eager {
	return &Eager{Child: child}
}

// Children implements LogicalPlan.
func (e *Eager) Children() []LogicalPlan { return []LogicalPlan{e.Child} }

// Vars implements LogicalPlan. Eager does not introduce new variables.
func (e *Eager) Vars() []string { return e.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// EntityCheck passes its child's rows on and fails on the first in which a variable
// that a pattern names as a node or a relationship holds something else. The
// translator puts it below a clause whose pattern names a variable of unknown kind,
// such as an UNWIND element: the compiler refuses the ones it knows (TCK Match1
// [11], Match2 [13]), and no operator above may read a number as the id of an
// entity. A null passes: it matches nothing, which the pattern decides.
type EntityCheck struct {
	// Child is the subplan whose rows are checked.
	Child LogicalPlan
	// Nodes, Rels and RelLists are the variables that must hold a node, a
	// relationship, and a list of relationships (`[rs*]`).
	Nodes, Rels, RelLists []string
}

// Children implements LogicalPlan.
func (c *EntityCheck) Children() []LogicalPlan { return []LogicalPlan{c.Child} }

// Vars implements LogicalPlan. EntityCheck does not introduce new variables.
func (c *EntityCheck) Vars() []string { return c.Child.Vars() }

// ─────────────────────────────────────────────────────────────────────────────

// Unwind expands a list-valued expression into one row per element, binding
// each element to ElementVar. It corresponds to the UNWIND clause.
type Unwind struct {
	// ListExpr is the parsed AST for the list expression, when available. Nil
	// means the expression could not be parsed; callers must fall back to a
	// static empty list. The executor uses ListExpr when non-nil.
	ListExpr ast.Expression
	// Child is the subplan that provides the context rows. May be nil when
	// UNWIND appears at the start of a query.
	Child LogicalPlan
	// ListExpression is the opaque string representation of the list expression.
	ListExpression string
	// ElementVar is the variable name bound to each list element.
	ElementVar string
}

// NewUnwind creates an Unwind operator with a string-only list expression.
func NewUnwind(listExpression, elementVar string, child LogicalPlan) *Unwind {
	return &Unwind{ListExpression: listExpression, ElementVar: elementVar, Child: child}
}

// NewUnwindExpr creates an Unwind operator with both the string and its parsed
// AST. The executor uses ListExpr when non-nil, falling back to an empty list.
func NewUnwindExpr(listExpression string, listExpr ast.Expression, elementVar string, child LogicalPlan) *Unwind {
	return &Unwind{ListExpression: listExpression, ListExpr: listExpr, ElementVar: elementVar, Child: child}
}

// Children implements LogicalPlan. Returns [Child] when Child is non-nil,
// otherwise nil.
func (u *Unwind) Children() []LogicalPlan {
	if u.Child == nil {
		return nil
	}
	return []LogicalPlan{u.Child}
}

// Vars implements LogicalPlan.
func (u *Unwind) Vars() []string { return []string{u.ElementVar} }

// ─────────────────────────────────────────────────────────────────────────────

// ProduceResults is the root operator of every logical plan tree. It names the
// final output columns that are returned to the query caller.
type ProduceResults struct {
	// Child is the subplan that produces the result rows.
	Child LogicalPlan
	// Columns is the ordered list of output column names.
	Columns []string
}

// NewProduceResults creates a ProduceResults operator.
func NewProduceResults(columns []string, child LogicalPlan) *ProduceResults {
	cp := make([]string, len(columns))
	copy(cp, columns)
	return &ProduceResults{Columns: cp, Child: child}
}

// Children implements LogicalPlan.
func (p *ProduceResults) Children() []LogicalPlan { return []LogicalPlan{p.Child} }

// Vars implements LogicalPlan.
func (p *ProduceResults) Vars() []string { return p.Columns }

// ─────────────────────────────────────────────────────────────────────────────
// Write operators
// ─────────────────────────────────────────────────────────────────────────────

// CreateNode creates a new graph node with the given labels and properties,
// binding it to NodeVar.
type CreateNode struct {
	// PropertiesExpr is the parsed AST for the property map, when available.
	// Non-nil when the property map contains non-literal expressions (variable
	// references, property accesses, arithmetic) that must be evaluated at
	// runtime against the current row. The physical builder uses PropertiesExpr
	// when non-nil to construct a per-row evaluation closure; nil means all
	// values were literals and Properties alone is sufficient.
	PropertiesExpr ast.Expression
	// Properties is the parsed property map (a *ast.MapLiteral, or a
	// *ast.Parameter for `CREATE (n $props)`); nil when absent. The exec
	// operator reads its keys directly, never from printed text (rmp #3180).
	Properties ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// NodeVar is the variable name bound to the newly created node.
	NodeVar string
	// Labels is the list of labels assigned to the new node.
	Labels []string
}

// NewCreateNode creates a CreateNode operator.
func NewCreateNode(nodeVar string, labels []string, properties ast.Expression, child LogicalPlan) *CreateNode {
	lb := make([]string, len(labels))
	copy(lb, labels)
	return &CreateNode{NodeVar: nodeVar, Labels: lb, Properties: properties, Child: child}
}

// NewCreateNodeExpr creates a CreateNode operator with a parsed AST for the
// property map. Use when the property map contains non-literal expressions that
// require runtime evaluation.
func NewCreateNodeExpr(nodeVar string, labels []string, properties, propertiesExpr ast.Expression, child LogicalPlan) *CreateNode {
	lb := make([]string, len(labels))
	copy(lb, labels)
	return &CreateNode{NodeVar: nodeVar, Labels: lb, Properties: properties, PropertiesExpr: propertiesExpr, Child: child}
}

// Children implements LogicalPlan.
func (c *CreateNode) Children() []LogicalPlan { return []LogicalPlan{c.Child} }

// Vars implements LogicalPlan.
func (c *CreateNode) Vars() []string { return []string{c.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// CreateRelationship creates a new graph relationship between two already-bound
// nodes, binding the new relationship to RelVar.
type CreateRelationship struct {
	// PropertiesExpr is the parsed AST for the property map, when available.
	// Non-nil when the property map contains non-literal expressions that must
	// be evaluated at runtime against the current row. See CreateNode.PropertiesExpr.
	PropertiesExpr ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// StartVar is the already-bound source node variable.
	StartVar string
	// EndVar is the already-bound destination node variable.
	EndVar string
	// RelVar is the variable name bound to the newly created relationship.
	RelVar string
	// RelType is the relationship type.
	RelType string
	// Properties is the parsed property map (a *ast.MapLiteral or a
	// *ast.Parameter); nil when absent. See [CreateNode.Properties].
	Properties ast.Expression
}

// NewCreateRelationship creates a CreateRelationship operator.
func NewCreateRelationship(startVar, endVar, relVar, relType string, properties ast.Expression, child LogicalPlan) *CreateRelationship {
	return &CreateRelationship{
		StartVar:   startVar,
		EndVar:     endVar,
		RelVar:     relVar,
		RelType:    relType,
		Properties: properties,
		Child:      child,
	}
}

// NewCreateRelationshipExpr creates a CreateRelationship operator with a parsed
// AST for the property map.
func NewCreateRelationshipExpr(startVar, endVar, relVar, relType string, properties, propertiesExpr ast.Expression, child LogicalPlan) *CreateRelationship {
	return &CreateRelationship{
		StartVar:       startVar,
		EndVar:         endVar,
		RelVar:         relVar,
		RelType:        relType,
		Properties:     properties,
		PropertiesExpr: propertiesExpr,
		Child:          child,
	}
}

// Children implements LogicalPlan.
func (c *CreateRelationship) Children() []LogicalPlan { return []LogicalPlan{c.Child} }

// Vars implements LogicalPlan.
func (c *CreateRelationship) Vars() []string { return []string{c.RelVar} }

// ─────────────────────────────────────────────────────────────────────────────

// SetProperty sets or updates a single property on a node or relationship.
type SetProperty struct {
	// ValueExpr is the parsed AST for the value expression when available.
	// The physical builder uses it to construct a per-row evaluator so that
	// non-literal RHS expressions (variable references, arithmetic, property
	// access, function calls) actually run against each input row instead of
	// silently failing the literal-parser fast path.
	ValueExpr ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// EntityVar is the already-bound node or relationship variable.
	EntityVar string
	// PropertyKey is the property key to set.
	PropertyKey string
	// Value is the opaque string representation of the new value expression.
	Value string
}

// NewSetProperty creates a SetProperty operator.
func NewSetProperty(entityVar, propertyKey, value string, child LogicalPlan) *SetProperty {
	return &SetProperty{
		EntityVar:   entityVar,
		PropertyKey: propertyKey,
		Value:       value,
		Child:       child,
	}
}

// NewSetPropertyExpr creates a SetProperty operator carrying the parsed AST
// for the value expression. The exec builder uses it to evaluate non-literal
// RHS expressions per row.
func NewSetPropertyExpr(entityVar, propertyKey, value string, valueExpr ast.Expression, child LogicalPlan) *SetProperty {
	return &SetProperty{
		EntityVar:   entityVar,
		PropertyKey: propertyKey,
		Value:       value,
		ValueExpr:   valueExpr,
		Child:       child,
	}
}

// Children implements LogicalPlan.
func (s *SetProperty) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan. SetProperty does not introduce new variables.
func (s *SetProperty) Vars() []string { return []string{s.EntityVar} }

// ─────────────────────────────────────────────────────────────────────────────

// SetAllProperties replaces or merges every property on an already-bound node
// or relationship per input row. It implements the Cypher SET entity-replace
// (`SET n = …`) and entity-append (`SET n += …`) forms.
//
// The source side may be one of:
//   - A bound entity reference (SourceVar non-empty): copy all of the source
//     entity's properties to the target.
//   - A literal map (MapLiteral non-empty): write each key/value pair as
//     parsed by the exec literal-map parser.
//   - A query parameter (ParamName non-empty): resolve at exec time.
//
// IsReplace=true models `SET n = …` semantics: every existing property of the
// target is removed before the source is applied. IsReplace=false models
// `SET n += …` semantics: existing properties are kept unless overwritten by
// a same-keyed entry in the source.
//
// In both modes, null values in the source map remove the matching property
// from the target.
type SetAllProperties struct {
	// MapAST carries the source map-literal AST when it contains a non-literal
	// value (a variable reference, property access, or arithmetic — e.g.
	// `SET n += {x: row.y}`). The physical builder installs a per-row map
	// evaluator from it so the row-driven values are written (and null-valued
	// keys removed). nil when the map is absent or every value is a literal
	// (or a $param, resolved at build time from MapLiteral).
	// Without it a row-driven map value silently degrades to null on the target.
	MapAST ast.Expression
	// ExprAST carries a whole map-valued RHS expression for the
	// `SET n = <expr>` / `SET n += <expr>` forms whose right-hand side is
	// neither a `{…}` literal, a bound entity variable, nor a `$param` — e.g.
	// `SET n = properties(m)`, a map projection, or coalesce. The physical
	// builder installs a per-row expression evaluator from it; the exec operator
	// dispatches on the evaluated value's runtime kind (map / node / relationship
	// / null / other). nil for the SourceVar, MapLiteral, and ParamName forms.
	// Without it such an openCypher-valid expression fails at build time (the
	// literal-map parser rejects the stringified expression).
	ExprAST ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// EntityVar is the already-bound node or relationship variable.
	EntityVar string
	// SourceVar names a bound node/relationship whose properties are copied.
	// Empty when the source is a literal map or a parameter reference.
	SourceVar string
	// MapLiteral holds the parsed literal map (e.g. `{a: 1, b: "x"}`). nil when
	// the source is a SourceVar, a parameter reference or an expression. The
	// exec operator reads its keys directly (rmp #3180).
	MapLiteral *ast.MapLiteral
	// ParamName holds the `$name` reference text (without the dollar sign)
	// when the source is a parameter. Empty otherwise.
	ParamName string
	// IsReplace selects `=` (true, replace) vs `+=` (false, merge) semantics.
	IsReplace bool
}

// NewSetAllPropertiesFromEntity creates a SetAllProperties operator copying
// every property from sourceVar (a bound node or relationship) to entityVar.
func NewSetAllPropertiesFromEntity(entityVar, sourceVar string, isReplace bool, child LogicalPlan) *SetAllProperties {
	return &SetAllProperties{
		EntityVar: entityVar,
		IsReplace: isReplace,
		SourceVar: sourceVar,
		Child:     child,
	}
}

// NewSetAllPropertiesFromMap creates a SetAllProperties operator writing every
// key/value pair from a literal map expression to entityVar.
func NewSetAllPropertiesFromMap(entityVar string, mapLiteral *ast.MapLiteral, isReplace bool, child LogicalPlan) *SetAllProperties {
	return &SetAllProperties{
		EntityVar:  entityVar,
		IsReplace:  isReplace,
		MapLiteral: mapLiteral,
		Child:      child,
	}
}

// NewSetAllPropertiesFromParam creates a SetAllProperties operator writing
// every key/value pair from the named query parameter to entityVar.
func NewSetAllPropertiesFromParam(entityVar, paramName string, isReplace bool, child LogicalPlan) *SetAllProperties {
	return &SetAllProperties{
		EntityVar: entityVar,
		IsReplace: isReplace,
		ParamName: paramName,
		Child:     child,
	}
}

// NewSetAllPropertiesFromExpr creates a SetAllProperties operator whose source
// is an arbitrary map-valued expression (exprAST) evaluated per row. It backs
// the `SET n = <expr>` / `SET n += <expr>` forms whose right-hand side is
// neither a `{…}` literal, a bound entity variable, nor a `$param` — e.g.
// `SET n = properties(m)`. The physical builder installs a per-row evaluator
// from exprAST; the exec operator dispatches on the evaluated value's kind.
func NewSetAllPropertiesFromExpr(entityVar string, exprAST ast.Expression, isReplace bool, child LogicalPlan) *SetAllProperties {
	return &SetAllProperties{
		EntityVar: entityVar,
		IsReplace: isReplace,
		ExprAST:   exprAST,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (s *SetAllProperties) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan. SetAllProperties does not introduce new
// variables. When a SourceVar is set, it is reported so plan walkers can see
// the dependency.
func (s *SetAllProperties) Vars() []string {
	if s.SourceVar != "" {
		return []string{s.EntityVar, s.SourceVar}
	}
	return []string{s.EntityVar}
}

// ─────────────────────────────────────────────────────────────────────────────

// SetLabels adds one or more labels to an already-bound node.
type SetLabels struct {
	// Child is the driving subplan.
	Child LogicalPlan
	// NodeVar is the already-bound node variable.
	NodeVar string
	// Labels is the list of labels to add.
	Labels []string
}

// NewSetLabels creates a SetLabels operator.
func NewSetLabels(nodeVar string, labels []string, child LogicalPlan) *SetLabels {
	lb := make([]string, len(labels))
	copy(lb, labels)
	return &SetLabels{NodeVar: nodeVar, Labels: lb, Child: child}
}

// Children implements LogicalPlan.
func (s *SetLabels) Children() []LogicalPlan { return []LogicalPlan{s.Child} }

// Vars implements LogicalPlan.
func (s *SetLabels) Vars() []string { return []string{s.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// RemoveProperty removes a single property from a node or relationship.
type RemoveProperty struct {
	// Child is the driving subplan.
	Child LogicalPlan
	// EntityVar is the already-bound node or relationship variable.
	EntityVar string
	// PropertyKey is the property key to remove.
	PropertyKey string
}

// NewRemoveProperty creates a RemoveProperty operator.
func NewRemoveProperty(entityVar, propertyKey string, child LogicalPlan) *RemoveProperty {
	return &RemoveProperty{EntityVar: entityVar, PropertyKey: propertyKey, Child: child}
}

// Children implements LogicalPlan.
func (r *RemoveProperty) Children() []LogicalPlan { return []LogicalPlan{r.Child} }

// Vars implements LogicalPlan.
func (r *RemoveProperty) Vars() []string { return []string{r.EntityVar} }

// ─────────────────────────────────────────────────────────────────────────────

// RemoveLabels removes one or more labels from an already-bound node.
type RemoveLabels struct {
	// Child is the driving subplan.
	Child LogicalPlan
	// NodeVar is the already-bound node variable.
	NodeVar string
	// Labels is the list of labels to remove.
	Labels []string
}

// NewRemoveLabels creates a RemoveLabels operator.
func NewRemoveLabels(nodeVar string, labels []string, child LogicalPlan) *RemoveLabels {
	lb := make([]string, len(labels))
	copy(lb, labels)
	return &RemoveLabels{NodeVar: nodeVar, Labels: lb, Child: child}
}

// Children implements LogicalPlan.
func (r *RemoveLabels) Children() []LogicalPlan { return []LogicalPlan{r.Child} }

// Vars implements LogicalPlan.
func (r *RemoveLabels) Vars() []string { return []string{r.NodeVar} }

// ─────────────────────────────────────────────────────────────────────────────

// DeleteNode deletes an already-bound node from the graph. The node must have
// no relationships; use DetachDelete to delete a node together with its
// relationships.
type DeleteNode struct {
	// TargetExpr is the parsed AST for the delete target when the target
	// is not a bare variable (e.g. `DELETE friends[$i]`, `DELETE map.key`,
	// `DELETE coll[0]`). When non-nil the exec builder uses it to evaluate
	// the target per row; the resulting NodeValue / IntegerValue identifies
	// the node to delete.
	TargetExpr ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// NodeVar is the already-bound node variable to delete.
	NodeVar string
}

// NewDeleteNodeExpr creates a DeleteNode operator carrying the parsed AST
// for the delete target. The exec builder evaluates the expression per row
// when the target is not a bare variable (e.g. `DELETE friends[$i]`,
// `DELETE map.key`).
func NewDeleteNodeExpr(nodeVar string, targetExpr ast.Expression, child LogicalPlan) *DeleteNode {
	return &DeleteNode{NodeVar: nodeVar, TargetExpr: targetExpr, Child: child}
}

// NewDeleteNode creates a DeleteNode operator.
func NewDeleteNode(nodeVar string, child LogicalPlan) *DeleteNode {
	return &DeleteNode{NodeVar: nodeVar, Child: child}
}

// Children implements LogicalPlan.
func (d *DeleteNode) Children() []LogicalPlan { return []LogicalPlan{d.Child} }

// Vars implements LogicalPlan.
//
// A target that is not a bare variable (`DELETE null`, `DELETE l[0]`) binds
// nothing, so it reports no variable: NodeVar then holds the expression's text,
// which is not a name in scope and must not reach `RETURN *` (rmp #3208).
func (d *DeleteNode) Vars() []string {
	if _, isVar := d.TargetExpr.(*ast.Variable); d.TargetExpr != nil && !isVar {
		return nil
	}
	return []string{d.NodeVar}
}

// ─────────────────────────────────────────────────────────────────────────────

// DeleteRelationship deletes an already-bound relationship from the graph.
type DeleteRelationship struct {
	// Child is the driving subplan.
	Child LogicalPlan
	// RelVar is the already-bound relationship variable to delete.
	RelVar string
}

// NewDeleteRelationship creates a DeleteRelationship operator.
func NewDeleteRelationship(relVar string, child LogicalPlan) *DeleteRelationship {
	return &DeleteRelationship{RelVar: relVar, Child: child}
}

// Children implements LogicalPlan.
func (d *DeleteRelationship) Children() []LogicalPlan { return []LogicalPlan{d.Child} }

// Vars implements LogicalPlan.
func (d *DeleteRelationship) Vars() []string { return []string{d.RelVar} }

// ─────────────────────────────────────────────────────────────────────────────

// DetachDelete deletes an already-bound node and all its incident relationships.
type DetachDelete struct {
	// TargetExpr is the parsed AST for the delete target when the target
	// is not a bare variable (e.g. `DETACH DELETE friends[$i]`,
	// `DETACH DELETE map.key`). Same role as DeleteNode.TargetExpr.
	TargetExpr ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// NodeVar is the already-bound node variable to delete.
	NodeVar string
}

// NewDetachDelete creates a DetachDelete operator.
func NewDetachDelete(nodeVar string, child LogicalPlan) *DetachDelete {
	return &DetachDelete{NodeVar: nodeVar, Child: child}
}

// NewDetachDeleteExpr creates a DetachDelete operator carrying the parsed
// AST for the delete target.
func NewDetachDeleteExpr(nodeVar string, targetExpr ast.Expression, child LogicalPlan) *DetachDelete {
	return &DetachDelete{NodeVar: nodeVar, TargetExpr: targetExpr, Child: child}
}

// Children implements LogicalPlan.
func (d *DetachDelete) Children() []LogicalPlan { return []LogicalPlan{d.Child} }

// Vars implements LogicalPlan.
//
// A target that is not a bare variable binds nothing; see [DeleteNode.Vars].
func (d *DetachDelete) Vars() []string {
	if _, isVar := d.TargetExpr.(*ast.Variable); d.TargetExpr != nil && !isVar {
		return nil
	}
	return []string{d.NodeVar}
}

// ─────────────────────────────────────────────────────────────────────────────

// Merge implements the MERGE clause: it matches the given pattern or creates it
// if absent. OnCreate and OnMatch hold the update expressions applied under each
// branch (opaque strings; a dedicated expression IR is introduced later).
type Merge struct {
	// Labels are the labels of the merged node, exactly as the parser read them.
	// The physical builder uses them; Pattern is display text, in which a label
	// holding punctuation is ambiguous (rmp #3780).
	Labels []string
	// OnCreateItems and OnMatchItems are the property and label items of the
	// ON CREATE SET and ON MATCH SET sub-clauses, in structured form. OnCreate
	// and OnMatch hold the same items as display text.
	OnCreateItems, OnMatchItems []MergeSetItem
	// NodePropsAST carries the property-map AST of the first node pattern in
	// the MERGE pattern, when present. The physical builder consults it to
	// decide whether the property map contains row-driven expressions (e.g.
	// `MERGE (p:Person {login: prop.login})` after an UNWIND) and, if so,
	// installs a per-row PropsEvalFn on the [exec.Merge] operator.
	// nil when no inline property map is present or when MERGE is shaped as
	// a relationship MERGE (handled by [MergeRelationship]).
	NodePropsAST ast.Expression
	// Child is the driving subplan.
	Child LogicalPlan
	// Pattern is the opaque string representation of the MERGE pattern.
	Pattern string
	// OnCreate is the list of update expression strings applied when the pattern
	// is created (the ON CREATE SET sub-clause).
	OnCreate []string
	// OnMatch is the list of update expression strings applied when the pattern
	// is matched (the ON MATCH SET sub-clause).
	OnMatch []string
	// BoundVars lists the variable names that are bound by the MERGE pattern and
	// made available downstream.
	BoundVars []string
	// OnCreateExprs / OnMatchExprs carry the parsed value-expression ASTs of
	// the ON CREATE / ON MATCH property-set items whose right-hand side is a
	// non-literal expression (e.g. `ON MATCH SET n.num = n.num + 1`). The
	// physical builder installs a per-row evaluator for each so the RHS is
	// evaluated against the matched/created row instead of being dropped as a
	// literal-parse failure. Literal RHS items are omitted (they use the
	// opaque-string fast path in [OnCreate]/[OnMatch]).
	OnCreateExprs []MergeSetExpr
	OnMatchExprs  []MergeSetExpr
	// OnCreateSetAll / OnMatchSetAll carry whole-entity ON CREATE / ON MATCH
	// SET items (`SET n = <expr>` / `SET n += <expr>`) whose target is a node
	// variable rather than a property. The per-property opaque-string path
	// drops such keyless items; the physical builder installs a per-row
	// expression evaluator for each so the whole map/entity value is written
	// (#2031).
	OnCreateSetAll []MergeSetAll
	OnMatchSetAll  []MergeSetAll
}

// MergeSetItem is one property item (`SET <TargetVar>.<Key> = <Value>`) or label
// item (`SET <TargetVar>:<Labels>`) of a MERGE's ON CREATE or ON MATCH list.
// Names are the parser's, never re-read from printed text (rmp #3780).
type MergeSetItem struct {
	TargetVar string
	// Key and Value are set for a property item; Value is the printed
	// right-hand side, which the exec layer parses when it is a literal.
	Key, Value string
	// Labels is set for a label item.
	Labels []string
	// Ord is the item's position in its list; see [MergeSetAll].
	Ord int
}

// MergeSetAll carries a whole-entity ON CREATE / ON MATCH SET item
// (`SET <TargetVar> = <Value>` / `SET <TargetVar> += <Value>`) on a MERGE. The
// physical builder installs a per-row evaluator for Value; the exec operator
// dispatches on the evaluated value's runtime kind (map / node / relationship /
// null / other). IsReplace selects `=` (true) vs `+=` (false).
type MergeSetAll struct {
	Value     ast.Expression
	TargetVar string
	IsReplace bool
	// Ord is the item's position in its ON CREATE / ON MATCH list. The exec
	// operators apply the items in that order, interleaving this list with the
	// per-property actions, so each item sees every earlier item's write (rmp
	// #2953).
	Ord int
}

// MergeSetExpr carries the parsed value-expression AST for a MERGE
// ON CREATE / ON MATCH property-set item whose right-hand side is a
// non-literal expression, so the physical builder can install a per-row
// evaluator (mirroring the regular SET operator's ValueEvalFn) instead of
// silently dropping the assignment when the RHS fails to parse as a literal.
//
// TargetVar and Key identify which entity property the item writes (the
// pattern node, bound endpoint, or relationship variable); Value is the
// right-hand-side expression evaluated per row.
type MergeSetExpr struct {
	Value     ast.Expression
	TargetVar string
	Key       string
	// Ord is the item's position in its ON CREATE / ON MATCH list. It keys the
	// item's evaluator, so two items writing the same property each run their
	// own right-hand side (rmp #2953).
	Ord int
}

// MergeRelationship is the relationship-pattern variant of [Merge]. It
// targets the single-hop MERGE shape `(src)-[r:T]->(dst)` where both
// endpoints are bound by an upstream operator (a preceding MATCH or
// CREATE). The physical builder emits an exec.MergeRelationship that
// checks for an existing edge between the bound endpoints with the
// requested type and creates one when absent. ON CREATE / ON MATCH
// actions targeting the relationship variable are applied to the
// matched-or-created edge.
//
// More elaborate MERGE shapes (multi-hop patterns, inline relationship
// properties, ON-actions on a different variable, re-asserted endpoint
// predicates) keep using the node-only [Merge] path.
type MergeRelationship struct {
	// RelPropsAST carries the inline relationship property-map AST when it
	// contains a non-literal value (a variable reference, property access,
	// or arithmetic expression — e.g. `{kind: r.pk}`). The physical builder
	// installs a per-row property evaluator from it so the map drives both
	// the match-search predicate and the created edge's properties. nil when
	// the map is absent or every value is a literal (or a $param, resolved at
	// build time from RelProps). Without it a row-driven
	// inline property silently degrades to null on the created edge, since
	// the literal-only parser drops the non-literal entry (fail-silent
	// Consistency defect).
	RelPropsAST ast.Expression
	// Child is the driving subplan that binds SrcVar and DstVar.
	Child LogicalPlan
	// SrcVar is the variable name of the source endpoint.
	SrcVar string
	// DstVar is the variable name of the destination endpoint.
	DstVar string
	// RelVar is the relationship variable name (may be empty for an
	// anonymous relationship).
	RelVar string
	// RelType is the relationship type label.
	RelType string
	// RelProps is the parsed inline relationship property predicate (a
	// *ast.MapLiteral, e.g. `{name: 'r2'}`). nil when the MERGE pattern
	// declares no inline properties on the relationship. When present the
	// exec operator filters the search by these properties and writes them on
	// creation.
	RelProps ast.Expression
	// OnCreate is the list of (key, value) pairs to set on the
	// relationship when a new edge is created.
	OnCreate []KVAction
	// OnMatch is the list of (key, value) pairs to set on the
	// relationship when an existing edge is matched.
	OnMatch []KVAction
	// OnCreateExprs / OnMatchExprs carry the value-expression ASTs of the
	// ON CREATE / ON MATCH property-set items whose right-hand side is a
	// non-literal expression (e.g. `ON MATCH SET r.n = r.n + 1`). See
	// [MergeSetExpr]; literal RHS items are omitted (handled via the
	// [KVAction] opaque-string fast path).
	OnCreateExprs []MergeSetExpr
	OnMatchExprs  []MergeSetExpr
	// Undirected reports whether the MERGE relationship pattern declares
	// an undirected hop (`MERGE (a)-[r:T]-(b)`). When true the exec
	// operator searches for an existing edge in either direction before
	// creating one (closes Merge5 [13]).
	Undirected bool
}

// KVAction is a (key, value) pair captured by the IR for MERGE
// ON CREATE / ON MATCH SET items.
//
// A whole-entity REPLACE item (`SET <relVar> = {…}` or `SET <relVar> = node`,
// the `=` operator) is encoded as a leading sentinel action with Replace=true,
// Key="" and Value=="" for the map form (RetainKeys lists the RHS keys that
// must survive the clear) or Value=="<sourceVar>" for the entity-copy form
// (RetainKeys nil — the retained set is the source entity's live property keys,
// resolved at write time). The sentinel is immediately followed by the per-key
// write actions for the map form, so the exec layer clears the edge's existing
// properties absent from the RHS before applying the writes. The mutate form
// (`SET <relVar> += {…}`) carries Replace=false and is purely additive.
type KVAction struct {
	Key   string
	Value string // opaque literal string (parsed at physical-build time)
	// RetainKeys lists the RHS property keys of a Replace map sentinel — the
	// keys that must NOT be cleared. Nil for an entity-copy Replace sentinel
	// (the retained set is the source entity's live keys, resolved at write
	// time) and for non-Replace actions.
	RetainKeys []string
	// Replace marks the leading sentinel of a whole-entity `=` replace group.
	// When true the exec layer clears the relationship's existing properties
	// that are absent from the RHS before applying the subsequent write
	// actions. Always false for the additive `+=` form and for
	// single-property `SET <relVar>.<key> = <value>` items.
	Replace bool
	// Ord is the position, in its ON CREATE / ON MATCH list, of the SET item
	// this action was extracted from. It keys the item's evaluator (rmp #2953).
	Ord int
}

// NewMergeRelationship creates a MergeRelationship operator without
// ON CREATE / ON MATCH actions.
func NewMergeRelationship(srcVar, dstVar, relVar, relType string, child LogicalPlan) *MergeRelationship {
	return &MergeRelationship{SrcVar: srcVar, DstVar: dstVar, RelVar: relVar, RelType: relType, Child: child}
}

// NewMergeRelationshipWithActions creates a MergeRelationship that also
// applies the supplied ON CREATE / ON MATCH actions.
func NewMergeRelationshipWithActions(srcVar, dstVar, relVar, relType string, onCreate, onMatch []KVAction, child LogicalPlan) *MergeRelationship {
	oc := make([]KVAction, len(onCreate))
	copy(oc, onCreate)
	om := make([]KVAction, len(onMatch))
	copy(om, onMatch)
	return &MergeRelationship{SrcVar: srcVar, DstVar: dstVar, RelVar: relVar, RelType: relType, OnCreate: oc, OnMatch: om, Child: child}
}

// Children implements LogicalPlan.
func (m *MergeRelationship) Children() []LogicalPlan { return []LogicalPlan{m.Child} }

// Vars implements LogicalPlan. The merged relationship introduces its
// variable into the downstream scope when named.
func (m *MergeRelationship) Vars() []string {
	if m.RelVar != "" {
		return []string{m.RelVar}
	}
	return nil
}

// NewMerge creates a Merge operator.
func NewMerge(pattern string, onCreate, onMatch, boundVars []string, child LogicalPlan) *Merge {
	oc := make([]string, len(onCreate))
	copy(oc, onCreate)
	om := make([]string, len(onMatch))
	copy(om, onMatch)
	bv := make([]string, len(boundVars))
	copy(bv, boundVars)
	return &Merge{
		Pattern:   pattern,
		OnCreate:  oc,
		OnMatch:   om,
		BoundVars: bv,
		Child:     child,
	}
}

// Children implements LogicalPlan.
func (m *Merge) Children() []LogicalPlan { return []LogicalPlan{m.Child} }

// Vars implements LogicalPlan.
func (m *Merge) Vars() []string { return m.BoundVars }

// ─────────────────────────────────────────────────────────────────────────────

// MergePatternEndpoint describes one node position in a [MergePattern] chain.
//
// When Bound is true, Var names a variable already bound by an earlier
// clause (a preceding MATCH/CREATE/MERGE/WITH); the physical operator pins
// it to its existing value and never searches for or creates a node for it.
// Labels/Props/PropsAST are unset in this case — openCypher forbids
// re-asserting new labels or properties on an already-bound MERGE variable
// (rejected at compile time by sema's VariableAlreadyBound check).
//
// When Bound is false, Var names a variable this MERGE clause introduces
// fresh: Labels and Props describe the node-pattern predicate used both
// to search for a satisfying node and, when the whole pattern's search
// fails, to create one.
type MergePatternEndpoint struct {
	// PropsAST carries the property-map AST when it contains non-literal
	// expressions (variable references, property accesses, parameters).
	// nil when the map is absent or fully literal, in which case Props
	// alone drives both the search predicate and the create-time write.
	PropsAST ast.Expression
	// Props is the parsed inline `{k: v, ...}` map (*ast.MapLiteral), nil
	// when absent.
	Props  ast.Expression
	Var    string
	Labels []string
	Bound  bool
}

// MergePatternHop describes one relationship connecting two consecutive
// [MergePatternEndpoint] positions in a [MergePattern] chain (position i to
// position i+1). Every field is fully resolved by sema before translation
// reaches this node: exactly one relationship type (zero or multiple types
// are rejected at compile time as NoSingleRelationshipType), never
// variable-length (rejected as CreatingVarLength), and the property map, when
// present, is never a bare parameter reference (rejected as
// InvalidParameterUse) — so RelProps/RelPropsAST only ever need to
// represent a `{k: v, ...}` map literal, exactly like [MergePatternEndpoint].
type MergePatternHop struct {
	// RelPropsAST carries the property-map AST when it contains non-literal
	// expressions; nil when the map is absent or fully literal.
	RelPropsAST ast.Expression
	// RelProps is the parsed inline `{k: v, ...}` map (*ast.MapLiteral), nil
	// when absent.
	RelProps   ast.Expression
	RelVar     string // "" for an anonymous relationship
	RelType    string
	Undirected bool
	// Reversed is true for an incoming `<-` pattern: chain positions stay in
	// pattern-declaration order, but the edge is stored/searched from the
	// NEXT position back to this one rather than this one to the next.
	Reversed bool
}

// MergePattern implements the compound MERGE clause: a chain of one or more
// relationship hops in which at least one node is NOT already bound by an
// earlier clause, so the whole pattern (every fresh node plus every
// relationship) must be searched for as one atomic unit and, when no joint
// match exists, created as one atomic unit — openCypher's whole-pattern
// MERGE semantics (never independently reuse an existing node for part of a
// pattern that fails to match as a whole).
//
// MergePattern complements [Merge] (a lone node, no relationship) and
// [MergeRelationship] (a single relationship hop whose endpoints are BOTH
// already bound and whose ON CREATE/ON MATCH actions target only the
// relationship — the narrower, more efficient case). The translator
// (mergeClause in cypher/ir/writes.go) routes a MERGE pattern with at least
// one relationship hop to whichever of the two IR nodes matches its exact
// shape, falling back to MergePattern for everything MergeRelationship's
// narrow fast path does not cover.
type MergePattern struct {
	Child LogicalPlan
	// Nodes holds one entry per chain position; len(Nodes) == len(Hops)+1.
	Nodes []MergePatternEndpoint
	// Hops holds one entry per relationship; Hops[i] connects Nodes[i] to
	// Nodes[i+1].
	Hops []MergePatternHop
	// OnCreate / OnMatch are the SET items as display text, the representation
	// [Merge] uses.
	OnCreate []string
	OnMatch  []string
	// OnCreateItems and OnMatchItems are those items in structured form, the one
	// the physical builder uses; see [Merge.OnCreateItems] (rmp #3780).
	OnCreateItems, OnMatchItems []MergeSetItem
	// OnCreateExprs / OnMatchExprs carry the value-expression ASTs of the
	// ON CREATE / ON MATCH property-set items whose right-hand side is a
	// non-literal expression. See [MergeSetExpr]; literal RHS items are
	// omitted (handled via the opaque-string fast path in [OnCreate]/[OnMatch]).
	OnCreateExprs []MergeSetExpr
	OnMatchExprs  []MergeSetExpr
	// OnCreateSetAll / OnMatchSetAll carry whole-entity ON CREATE / ON MATCH
	// SET items on a chain node variable, which the per-property opaque-string
	// path drops. See [MergeSetAll] (#2031).
	OnCreateSetAll []MergeSetAll
	OnMatchSetAll  []MergeSetAll
}

// NodesRead returns the positions of the fresh nodes of m whose variables props reads,
// the first position of a repeated one.
func (m *MergePattern) NodesRead(props ast.Expression) []int {
	if props == nil {
		return nil
	}
	var out []int
	readsName(props, func(name string) bool {
		i := slices.IndexFunc(m.Nodes, func(n MergePatternEndpoint) bool { return !n.Bound && n.Var == name })
		if i >= 0 && !slices.Contains(out, i) {
			out = append(out, i)
		}
		return false
	})
	return out
}

// NewMergePattern creates a MergePattern operator for the chain described by
// nodes and hops. len(nodes) must equal len(hops)+1.
func NewMergePattern(nodes []MergePatternEndpoint, hops []MergePatternHop, onCreate, onMatch []string, child LogicalPlan) *MergePattern {
	ns := make([]MergePatternEndpoint, len(nodes))
	copy(ns, nodes)
	hs := make([]MergePatternHop, len(hops))
	copy(hs, hops)
	oc := make([]string, len(onCreate))
	copy(oc, onCreate)
	om := make([]string, len(onMatch))
	copy(om, onMatch)
	return &MergePattern{
		Nodes: ns, Hops: hs,
		OnCreate: oc, OnMatch: om,
		Child: child,
	}
}

// Children implements LogicalPlan.
func (m *MergePattern) Children() []LogicalPlan { return []LogicalPlan{m.Child} }

// Vars implements LogicalPlan: only the FRESH nodes (and named
// relationships) are newly bound by this node — an already-bound endpoint
// was introduced by an earlier clause and must not be reported again here.
func (m *MergePattern) Vars() []string {
	var out []string
	for _, n := range m.Nodes {
		if !n.Bound && n.Var != "" {
			out = append(out, n.Var)
		}
	}
	for _, h := range m.Hops {
		if h.RelVar != "" {
			out = append(out, h.RelVar)
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Procedure call operator
// ─────────────────────────────────────────────────────────────────────────────

// ProcedureCall invokes a stored procedure and binds its yield columns. It
// corresponds to CALL procedure(…) YIELD col1, col2 in Cypher.
type ProcedureCall struct {
	// Child is the driving subplan. May be nil when CALL appears at the start
	// of a query.
	Child LogicalPlan
	// Name is the bare procedure name.
	Name string
	// Namespace is the optional namespace path of the procedure
	// (e.g. ["apoc", "algo"] for apoc.algo.dijkstra).
	Namespace []string
	// Arguments holds the text of the argument expressions, which is what a plan
	// shows.
	Arguments []string
	// ArgExprs holds the argument expressions, parallel to Arguments. It is what
	// the executor evaluates. The translator sets it; it is nil on a node built from
	// text alone, whose arguments can only be variables and literals.
	ArgExprs []ast.Expression
	// YieldVars is the ordered list of variable names produced by the YIELD
	// clause. An empty slice means YIELD * (all output columns).
	YieldVars []string
	// YieldSourceNames is the parallel list of declared procedure-output
	// names that each YieldVars entry binds (the LHS in `YIELD col AS alias`,
	// or the same name as YieldVars when no AS rename is present). Used by
	// the physical builder to map yield aliases to the procedure's declared
	// output column index, so `CALL proc(…) YIELD b, a` (procedure declares
	// outputs in order a, b) reads each column from the correct slot.
	// Empty slice means defaulted to YieldVars (no AS rename).
	YieldSourceNames []string
}

// NewProcedureCall creates a ProcedureCall operator.
func NewProcedureCall(namespace []string, name string, arguments, yieldVars []string, child LogicalPlan) *ProcedureCall {
	ns := make([]string, len(namespace))
	copy(ns, namespace)
	args := make([]string, len(arguments))
	copy(args, arguments)
	yv := make([]string, len(yieldVars))
	copy(yv, yieldVars)
	return &ProcedureCall{
		Namespace: ns,
		Name:      name,
		Arguments: args,
		YieldVars: yv,
		Child:     child,
	}
}

// Children implements LogicalPlan. Returns [Child] when Child is non-nil,
// otherwise nil.
func (p *ProcedureCall) Children() []LogicalPlan {
	if p.Child == nil {
		return nil
	}
	return []LogicalPlan{p.Child}
}

// Vars implements LogicalPlan.
func (p *ProcedureCall) Vars() []string { return p.YieldVars }
