package exec

// merge_pattern.go — compound MERGE pattern: a chain of one or more
// relationship hops where at least one node in the chain is NOT already
// bound by an earlier clause, so the whole pattern (every fresh node plus
// every relationship) must be searched for as one atomic unit and, when no
// joint match exists, created as one atomic unit.
//
// This complements [Merge] (a lone node, no relationship) and
// [MergeRelationship] (a single relationship hop whose endpoints are BOTH
// already bound — the narrower, more efficient fast path). MergePattern is
// the general case: 2026-07-02 production-readiness audit finding (round 2)
// "MERGE compound-pattern silently drops data" — `MERGE (a:L1{p:1})-[:R]->
// (b:L2{p:2})` used to create only the leading node and silently discard
// the relationship and the second node, with no error.
//
// # Algorithm
//
// Per driving row: walk the chain left to right. Position 0's candidate set
// is either {its bound value} (if bound) or every node satisfying its
// label/property predicate (a full scan, via [searchMergeNodes] — if fresh).
// Each subsequent position's candidate set is computed by expanding every
// current partial binding's frontier node along the connecting hop
// (OutNeighbours / InNeighbours, filtered by the hop's relationship type and
// property predicate) and then filtering by the next position's own
// predicate — an exact-value filter when bound, a label/property filter when
// fresh. This is a left-deep nested-loop join anchored at position 0,
// producing zero or more complete joint bindings.
//
//   - Zero bindings: the whole pattern must be created. Every fresh node is
//     created (in chain order, so a later hop can reference an earlier
//     fresh node's freshly-minted key) and every hop's relationship is
//     created connecting consecutive positions. Never reuse an existing
//     node for part of a pattern that failed to match as a whole — this is
//     openCypher's documented, intentional MERGE semantics, not a defect to
//     avoid (Neo4j Cypher Manual, MERGE section).
//   - One or more bindings: emit one output row per binding (mirroring how
//     a MATCH of the same pattern would fan out), running ON MATCH SET
//     against each.
//
// ON CREATE / ON MATCH SET actions may target ANY variable in the pattern —
// a fresh node, a bound node, or a hop's relationship variable — dispatched
// by the pre-parsed [mergeAction.nodeVar] against the chain's variable names.
//
// # Scope
//
// Handles a chain of any length (one or more hops); each hop's relationship
// pattern must declare at most one type (multi-type / typeless / variable-
// length relationships cannot be created and are rejected upstream, matching
// [MergeRelationship]'s and CREATE's existing constraints). The IR translator
// (mergeClause in cypher/ir/writes.go) is responsible for rejecting any
// pattern shape this operator does not support with a clear compile-time
// error rather than routing it here — MergePattern assumes its input is
// already a well-formed chain.
//
// # Parallel-relationship multiplicity
//
// A [binding] carries, for every hop, the stable handle and stored order of
// the ONE relationship instance it binds, so when two or more parallel
// relationships satisfy a hop between the same resolved node pair,
// [MergePattern.expandCandidates] fans out one binding per matching instance —
// MERGE's match multiplicity equals the equivalent MATCH's (rmp #1875), and
// every row, every ON MATCH write and every emitted relationship value names
// its own instance (rmp #2939). Instances are enumerated from the adjacency by
// handle ([GraphMutator.EdgeHandles]) and each is tested against the hop's type
// and inline properties through its OWN by-handle metadata, never through the
// pair's coalesced union and never through a CREATE ordinal, which recovery
// does not rebuild.
//
// # Concurrency
//
// MergePattern is NOT safe for concurrent use: one operator tree is driven by one
// goroutine. Its search-then-create sequence is NOT race-free against other
// writers — nothing serialises them since rmp #2306 — exactly as for
// [MergeRelationship]. See [Merge] for the measured behaviour and the
// uniqueness-constraint remedy.
//
// # Atomicity
//
// MergePattern performs no transaction or undo bookkeeping of its own — it
// only calls plain [GraphMutator] methods, each a write of the caller's
// storage transaction. Atomicity across the whole created
// pattern (all nodes and relationships appearing together, or not at all)
// is provided entirely by the statement's storage transaction
// (Engine.RunInTx), exactly as for [MergeRelationship] and
// [CreateNode]/[CreateRelationship].

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// mergePatternNode describes one node position in the chain.
type mergePatternNode struct {
	propsEvalFn PropsEvalFn // nil when every property is a literal
	varName     string
	propsMap    ast.Expression // inline property map (*ast.MapLiteral), nil when absent
	labels      []string
	props       []propLiteral // static (literal) props, resolved once from propsMap
	col         int           // valid when bound: input-row column holding the NodeID
	outCol      int           // output-row column for this position's binding; -1 if none
	// aliasOf is 1 + the index of the earlier fresh position this one repeats,
	// in a cyclic pattern such as `MERGE (a)-[:R]->(b)-[:R]->(a)`; 0 when the
	// position introduces its own node (rmp #3209).
	aliasOf int
	// reads are the positions whose nodes the property map reads.
	reads  []int
	bound  bool
	parsed bool
}

// mergePatternHop describes one relationship hop connecting chain positions
// i and i+1. Nodes always stay in pattern-declaration order, so an incoming
// hop `(a)<-[:T]-(b)` — position i is `a`, position i+1 is `b`, but the edge
// is stored/searched from b to a — sets reversed=true rather than swapping
// the chain positions themselves; swapping would break a later hop's
// reference to "the node just mentioned".
type mergePatternHop struct {
	// relPropsEvalFn evaluates this hop's inline relationship property map
	// against the driving row when it carries a non-literal value (e.g.
	// `(a)-[:R {kind: row.pk}]->(b)`). nil when every value is a literal
	// ($param references are resolved at build time into relProps via
	// [MergePattern.WithParams]). The merged (literal ∪ dynamic) set drives
	// BOTH the existing-edge search predicate and the created edge's
	// properties — without it a row-driven inline property is silently dropped
	// (stored as null on the created edge).
	relPropsEvalFn PropsEvalFn
	relVar         string
	relType        string
	relPropsMap    ast.Expression // inline property map (*ast.MapLiteral), nil when absent
	relProps       []propLiteral
	relCol         int // -1 if anonymous
	parsed         bool
	// reads are the positions whose nodes the property map reads (e.g.
	// `(a)-[:R {k: a.id}]->(b)`). Such a hop cannot use the once-per-driving-row
	// property precomputation (which is evaluated before any position is bound);
	// it is re-evaluated per binding against a row widened with the bound nodes,
	// on both the search and create paths (#2024). Empty for the common
	// case, which keeps the precompute fast path intact.
	reads      []int
	undirected bool
	reversed   bool // true for `<-`: the edge runs position i+1 → position i
}

// storageOrder returns the (src, dst) chain-position indices in EDGE-STORAGE
// order for the hop connecting chain positions i and i+1 — (i, i+1) normally,
// swapped when the hop is reversed (an incoming `<-` pattern).
func (h *mergePatternHop) storageOrder(i int) (srcIdx, dstIdx int) {
	if h.reversed {
		return i + 1, i
	}
	return i, i + 1
}

// directions reports which storage direction(s) satisfy this hop when
// walking from a chain position's key: forward only for a plain hop,
// reverse only when reversed, or both when undirected. Shared by
// [MergePattern.expandCandidates] (neighbour walk) and
// [MergePattern.hopMultiplicity] (parallel-edge count) so the two stay in
// lockstep.
func (h *mergePatternHop) directions() (checkForward, checkReverse bool) {
	return h.undirected || !h.reversed, h.undirected || h.reversed
}

// MergePattern matches-or-creates a chain of one or more relationship hops
// in which at least one node is not already bound. See the package doc
// above for the full algorithm.
type MergePattern struct {
	child   Operator
	mutator GraphMutator
	ctx     context.Context //nolint:containedctx // stored for per-Next ctx check

	// onCreateEvals / onMatchEvals map an action's target (via
	// [MergeActionEvalKey]) to a per-row RHS evaluator for a non-literal
	// ON CREATE / ON MATCH SET expression targeting any chain node or hop
	// relationship variable (e.g. `ON MATCH SET n.num = n.num + 1`). nil
	// when every action's RHS is a literal. See [MergePattern.applyAction].
	onCreateEvals map[string]ValueEvalFn
	onMatchEvals  map[string]ValueEvalFn

	reg *ConstraintRegistry // nil means no enforcement
	mgr *index.Manager      // nil when reg is nil

	// labelSrc narrows the anchor-node search to a label posting list instead
	// of every interned node (#2217). nil falls back to the full walk.
	labelSrc MergeLabelSource

	// rowScope maps every variable visible in the emitted row to its column, and
	// outerRelCols carries the endpoint/handle triplet an [Expand] leaves in the
	// row for each relationship variable a PRECEDING clause bound. Together they
	// let an ON CREATE / ON MATCH action reach a target this pattern does not
	// itself bind — see [resolveRowEntity] and rmp #2511. Both nil when the
	// builder threads none in, which degrades to the pattern-local dispatch this
	// operator had before.
	rowScope     map[string]int
	outerRelCols map[string]RelCols

	nodes           []mergePatternNode
	hops            []mergePatternHop // len(hops) == len(nodes)-1
	onCreateActions []mergeAction
	onMatchActions  []mergeAction
	// onCreateSetAll / onMatchSetAll carry whole-entity ON CREATE / ON MATCH
	// SET actions (`SET n = <expr>` / `SET n += <expr>`) on a chain node,
	// which the per-property [parseMergeActions] path drops (#2031).
	onCreateSetAll []MergeSetAllAction
	onMatchSetAll  []MergeSetAllAction
	checkTarget    MergeTargetCheck
	// iteration state, reset per child row
	matched    []Row
	createdRow Row
	// hopPropsForRow holds each hop's effective inline relationship property set
	// (literals merged with any non-literal per-row values) computed ONCE per
	// driving row in [MergePattern.runForRow]. Both the search predicate
	// ([MergePattern.expandCandidates]) and the create write
	// ([MergePattern.createChain]) read the same entry, so a non-deterministic
	// value (e.g. `{t: timestamp()}`) is evaluated once — the created edge
	// stores exactly the value the search matched on — and a non-literal map is
	// not re-evaluated once per frontier binding. Indexed by hop position; len
	// == len(hops) after runForRow computes it.
	hopPropsForRow [][]propLiteral
	// nodePropsForRow is the same per node position; an entry whose map reads another
	// position is nil.
	nodePropsForRow [][]propLiteral
	// handleBuf is the reusable buffer [GraphMutator.EdgeHandles] appends a
	// pair's slot handles to while a hop's instances are enumerated, so the
	// per-candidate enumeration does not allocate once it has grown. It starts
	// on handleArr, which covers a pair of a few parallel relationships.
	handleBuf []uint64
	handleArr [4]uint64

	matchedIdx int

	created   bool
	done      bool
	firedOnce bool
	// leadingClause records that this MERGE is the LEADING clause of its query —
	// it has no driving clause at all, so its child is the synthetic single-row
	// leaf rather than a real subplan. Decided by plan shape in the physical
	// builder (see [MergePattern.WithLeadingClause]), never inferred at runtime
	// from whether rows arrived (rmp #2512).
	leadingClause bool

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewMergePattern creates an empty MergePattern; call AddBoundNode/
// AddFreshNode once per chain position (in order) and AddHop once per
// relationship (len(hops) == positions added - 1), then WithActions.
func NewMergePattern(child Operator, mutator GraphMutator) *MergePattern {
	return &MergePattern{child: child, mutator: mutator}
}

// AddBoundNode appends a chain position whose value is already bound by an
// earlier clause, read from input-row column col.
func (op *MergePattern) AddBoundNode(varName string, col int) *MergePattern {
	op.nodes = append(op.nodes, mergePatternNode{varName: varName, bound: true, col: col, outCol: -1})
	return op
}

// AddFreshNode appends a chain position this MERGE clause introduces fresh.
// outCol is the output-row column that receives the matched-or-created
// NodeID as an expr.IntegerValue; pass -1 if the variable is never
// referenced downstream (still searched/created, just not projected). props is
// the node's parsed inline property map (a *ast.MapLiteral), nil when absent;
// its keys are used verbatim.
//
// A non-empty varName that an earlier fresh position already carries names
// the SAME node: the pattern is cyclic (`(a)-[:R]->(b)-[:R]->(a)`). The search
// then requires that position to be the node bound at the earlier one, and the
// create step reuses that node instead of creating another, so the whole
// pattern is matched or created as one unit, as openCypher MERGE requires
// (rmp #3209). Its labels and properties, when given, constrain and are
// written to that one node.
func (op *MergePattern) AddFreshNode(varName string, labels []string, props ast.Expression, outCol int) *MergePattern {
	n := mergePatternNode{varName: varName, bound: false, labels: labels, propsMap: props, outCol: outCol}
	if varName != "" {
		for i := range op.nodes {
			if !op.nodes[i].bound && op.nodes[i].aliasOf == 0 && op.nodes[i].varName == varName {
				n.aliasOf = i + 1
				break
			}
		}
	}
	op.nodes = append(op.nodes, n)
	return op
}

// WithLabelSource attaches the label posting-list source that narrows the
// anchor-node search to the nodes carrying a pattern label, instead of every
// interned node (#2217). src may be nil, which keeps the full walk. Returns op
// for chaining.
func (op *MergePattern) WithLabelSource(src MergeLabelSource) *MergePattern {
	op.labelSrc = src
	return op
}

// WithNodePropsEvalFn attaches a per-row property evaluator to the
// most-recently-added fresh node (mirroring [CreateNode.WithPropsEvalFn|
// CreateNode.WithPropsEvalFn]). Used when that node's property map contains
// non-literal expressions (parameters, variable references) that
// [propMapDeferred] cannot resolve at plan-construction time; the dynamic
// entries are merged with the map's literal entries at both search and
// create time (see [mergeProps]), taking precedence on key collision. Without
// this, a node position's parameterised properties would be silently
// dropped from both the search predicate and the created node — the same
// defect class this operator exists to eliminate.
//
// The map may read every node to its left; [MergePattern.WithNodePropsReading] says
// which ones it reads.
func (op *MergePattern) WithNodePropsEvalFn(fn PropsEvalFn) *MergePattern {
	last := len(op.nodes) - 1
	return op.WithNodePropsReading(last, fn, positionsBelow(last))
}

// WithNodePropsReading is [MergePattern.WithNodePropsEvalFn] for position i and a map
// that reads the nodes at the positions reads, on either side of i. A map that reads
// none is evaluated once per driving row. The others are evaluated against the nodes of
// a binding; the references must not form a cycle.
func (op *MergePattern) WithNodePropsReading(i int, fn PropsEvalFn, reads []int) *MergePattern {
	if i >= 0 && i < len(op.nodes) && fn != nil {
		op.nodes[i].propsEvalFn, op.nodes[i].reads = fn, reads
	}
	return op
}

// positionsBelow returns the positions 0 to n-1.
func positionsBelow(n int) []int {
	out := make([]int, 0, max(n, 0))
	for i := range n {
		out = append(out, i)
	}
	return out
}

// effectiveNodeProps returns n's property predicate for childRow: its
// static literal entries merged with any per-row dynamic entries. Returns
// n.props unchanged (no allocation) when n has no evaluator, matching
// [mergeProps]'s zero-cost fast path for the common all-literal case.
func (op *MergePattern) effectiveNodeProps(n *mergePatternNode, childRow Row) ([]propLiteral, error) {
	return mergeProps(n.props, n.propsEvalFn, childRow)
}

// WithHopPropsEvalFn attaches a per-row property evaluator to the
// most-recently-added hop (mirroring [MergePattern.WithNodePropsEvalFn]). Used
// when that hop's relationship property map contains a non-literal expression
// (a variable reference, property access, or arithmetic — e.g.
// `(a)-[:R {kind: row.pk}]->(b)`) that [propMapDeferred] cannot resolve at
// plan-construction time. The dynamic entries are merged with the map's literal
// entries at both search and create time (see [MergePattern.effectiveHopProps]),
// taking precedence on key collision. Without this, a hop's row-driven
// relationship property would be silently dropped from both the search
// predicate and the created edge — the same defect class this operator exists
// to eliminate, previously rejected at build time on the compound-pattern path.
func (op *MergePattern) WithHopPropsEvalFn(fn PropsEvalFn) *MergePattern {
	if len(op.hops) == 0 || fn == nil {
		return op
	}
	op.hops[len(op.hops)-1].relPropsEvalFn = fn
	return op
}

// MarkHopRefsPatternNode flags the most-recently-added hop as having an inline
// relationship property map that references an earlier same-pattern node, so
// its properties are evaluated per binding rather than via the once-per-row
// precomputation (#2024). Returns op for chaining.
func (op *MergePattern) MarkHopRefsPatternNode() *MergePattern {
	if last := len(op.hops) - 1; last >= 0 {
		op.hops[last].reads = positionsBelow(last + 1)
	}
	return op
}

// WithHopPropsReading is [MergePattern.WithHopPropsEvalFn] for a map that reads the nodes
// at the positions reads, on either side of the hop.
func (op *MergePattern) WithHopPropsReading(fn PropsEvalFn, reads []int) *MergePattern {
	if last := len(op.hops) - 1; last >= 0 && fn != nil {
		op.hops[last].relPropsEvalFn, op.hops[last].reads = fn, reads
	}
	return op
}

// effectiveHopProps returns h's relationship property predicate for childRow:
// its static literal entries merged with any per-row dynamic entries. Returns
// h.relProps unchanged (no allocation) when h has no evaluator, matching
// [mergeProps]'s zero-cost fast path for the common all-literal case.
func (op *MergePattern) effectiveHopProps(h *mergePatternHop, childRow Row) ([]propLiteral, error) {
	return mergeProps(h.relProps, h.relPropsEvalFn, childRow)
}

// AddHop appends the relationship connecting the two most-recently-added
// chain positions. relCol is the output-row column for a named relationship
// variable, or -1 for an anonymous one. reversed is true for an incoming
// `<-` pattern, where the edge is stored from the next chain position back
// to the current one. relProps is the hop's parsed inline property map (a
// *ast.MapLiteral), nil when absent; its keys are used verbatim.
func (op *MergePattern) AddHop(relVar string, relCol int, relType string, relProps ast.Expression, undirected, reversed bool) *MergePattern {
	op.hops = append(op.hops, mergePatternHop{relVar: relVar, relCol: relCol, relType: relType, relPropsMap: relProps, undirected: undirected, reversed: reversed})
	return op
}

// WithParams attaches query parameters for $name substitution in every
// node's and every hop's inline property map, re-resolving each present map
// with parameter references resolved to concrete literal values.
// Mirrors [CreateNode.WithParams]: resolving parameters once here, at build
// time, is cheaper than a per-row [PropsEvalFn] and is correct because
// parameter values are constant for the whole query execution. Must be
// called after every AddBoundNode/AddFreshNode/AddHop call it should cover.
func (op *MergePattern) WithParams(params map[string]expr.Value) (*MergePattern, error) {
	if len(params) == 0 {
		return op, nil
	}
	for i := range op.nodes {
		n := &op.nodes[i]
		if isNilPropMap(n.propsMap) {
			continue
		}
		props, err := propMapWithParams(n.propsMap, params, true)
		if err != nil {
			return nil, fmt.Errorf("exec: MergePattern: parse node %q properties %q: %w", n.varName, propMapText(n.propsMap), err)
		}
		n.props = props
		n.parsed = true
	}
	for i := range op.hops {
		h := &op.hops[i]
		if isNilPropMap(h.relPropsMap) {
			continue
		}
		props, err := propMapWithParams(h.relPropsMap, params, true)
		if err != nil {
			return nil, fmt.Errorf("exec: MergePattern: parse relationship properties %q: %w", propMapText(h.relPropsMap), err)
		}
		h.relProps = props
		h.parsed = true
	}
	return op, nil
}

// WithActions parses and attaches ON CREATE / ON MATCH SET items given as text
// (see [parseMergeActions] for its limits; the engine uses
// [MergePattern.WithActionItems]). Each item may target any
// variable in the chain (a fresh node, a bound node, or a hop's relationship
// variable) — dispatched at apply time by the parsed action's target name.
func (op *MergePattern) WithActions(onCreateStrs, onMatchStrs []string) (*MergePattern, error) {
	oc, err := parseMergeActions(onCreateStrs)
	if err != nil {
		return nil, fmt.Errorf("exec: MergePattern: parse ON CREATE actions: %w", err)
	}
	om, err := parseMergeActions(onMatchStrs)
	if err != nil {
		return nil, fmt.Errorf("exec: MergePattern: parse ON MATCH actions: %w", err)
	}
	op.onCreateActions = oc
	op.onMatchActions = om
	return op, nil
}

// WithActionItems attaches the ON CREATE / ON MATCH property and label items in
// structured form, replacing any that [MergePattern.WithActions] parsed from
// text. Returns op for chaining.
func (op *MergePattern) WithActionItems(onCreate, onMatch []MergeItem) *MergePattern {
	op.onCreateActions = mergeActionsOf(onCreate)
	op.onMatchActions = mergeActionsOf(onMatch)
	return op
}

// WithActionEvals attaches per-row RHS evaluators for ON CREATE / ON MATCH
// property-set items whose right-hand side is a non-literal expression
// (keyed by [MergeActionEvalKey] on the target variable and property key).
// Without these, an expression such as `ON MATCH SET n.num = n.num + 1`
// fails to parse as a literal and is dropped (#1965). Returns op for chaining.
func (op *MergePattern) WithActionEvals(onCreate, onMatch map[string]ValueEvalFn) *MergePattern {
	op.onCreateEvals = onCreate
	op.onMatchEvals = onMatch
	return op
}

// WithSchema attaches the full row scope: every variable visible in the row this
// operator emits, mapped to its column. It is what lets an ON CREATE / ON MATCH
// action name a target bound by a PRECEDING clause instead of by this pattern
// (rmp #2511). The map must be the snapshot taken after every one of this
// pattern's own columns was assigned, so it describes the emitted row exactly.
// Returns op for chaining.
func (op *MergePattern) WithSchema(schema map[string]int) *MergePattern {
	op.rowScope = schema
	return op
}

// WithOuterRelCols attaches, per relationship variable bound by a preceding
// clause, the (src, edge, dst) column triplet the [Expand] operator writes into
// the row. Without it such a variable's column holds a bare handle this operator
// cannot tell from a NodeID, so an action targeting it could not be resolved
// (rmp #2511). May be nil. Returns op for chaining.
func (op *MergePattern) WithOuterRelCols(cols map[string]RelCols) *MergePattern {
	op.outerRelCols = cols
	return op
}

// resolveOuterEntity resolves an action target that names neither a chain node
// nor a chain hop, against the full row scope attached by [MergePattern.WithSchema]
// and [MergePattern.WithOuterRelCols]. Reports ok=false for a target that is not
// an entity in scope, which the callers treat exactly as they always treated an
// unresolvable target: skip, do not error.
func (op *MergePattern) resolveOuterEntity(varName string, row Row) (entityBinding, bool) {
	if op.rowScope == nil {
		return entityBinding{}, false
	}
	return resolveRowEntity(varName, op.rowScope, op.outerRelCols, row, op.mutator)
}

// WithTargetCheck attaches the check of the action targets a preceding clause
// computed; see [MergeTargetCheck]. Returns op for chaining.
func (op *MergePattern) WithTargetCheck(check MergeTargetCheck) *MergePattern {
	op.checkTarget = check
	return op
}

// WithSetAllActions attaches whole-entity ON CREATE / ON MATCH SET actions
// (`SET n = <expr>` / `SET n += <expr>`) on a chain node variable, which the
// per-property action path cannot represent. Each is evaluated per row and
// applied via [applyWholeEntityValueToNode] (#2031). Returns op for chaining.
func (op *MergePattern) WithSetAllActions(onCreate, onMatch []MergeSetAllAction) *MergePattern {
	op.onCreateSetAll = onCreate
	op.onMatchSetAll = onMatch
	return op
}

// applySetAllAction applies one whole-entity SET action to the chain node OR
// chain relationship it names (resolved via b), dispatching on the target
// variable exactly as [MergePattern.applyAction] does for the per-property
// form.
//
// The relationship arm used to be absent: a relationship target was skipped as
// "left to the relationship machinery", meaning [MergeRelationship]'s KVAction
// path. But that path only runs when BOTH endpoints are already bound and the
// right-hand side is an all-literal map — every other shape routes here, a
// variable included (rmp #3908), so the write had no owner and was lost silently,
// with no error and no +properties (rmp #2510). The per-property form (`ON CREATE SET r.k = v`) was never lost
// because applyAction has always had the relationship arm; that asymmetry is
// what hid the defect.
//
// The third arm — a target bound by a clause PRECEDING the MERGE — was absent for
// the same reason and lost its write the same way, in BOTH action paths this time
// (rmp #2511). It runs last, so a chain node or chain hop of the same name still
// takes precedence, exactly as it did before.
func (op *MergePattern) applySetAllAction(b binding, evalRow Row, a MergeSetAllAction) error {
	if idx, ok := op.nodeIndexByVar(a.TargetVar); ok {
		nodeKey, resolved := op.mutator.ResolveNodeLabel(b[idx].node)
		if !resolved {
			return nil
		}
		v, err := a.Eval(evalRow)
		if err != nil {
			return err
		}
		if err := applyWholeEntityValueToNode(op.mutator, a.TargetVar, nodeKey, a.IsReplace, v); err != nil {
			return err
		}
		return nil
	}
	if hopIdx, ok := op.hopIndexByRelVar(a.TargetVar); ok {
		srcIdx, dstIdx := b.hopStorageOrder(hopIdx)
		srcKey, ok1 := op.mutator.ResolveNodeLabel(b[srcIdx].node)
		dstKey, ok2 := op.mutator.ResolveNodeLabel(b[dstIdx].node)
		if !ok1 || !ok2 {
			return nil
		}
		v, err := a.Eval(evalRow)
		if err != nil {
			return err
		}
		handle := b.hopHandle(hopIdx)
		if err := applyWholeEntityValueToEdge(
			op.mutator, a.TargetVar, srcKey, dstKey, handle, a.IsReplace, v,
		); err != nil {
			return err
		}
		return nil
	}
	// Not a chain variable: a node or relationship bound by a preceding
	// clause is still a legitimate target (rmp #2511). A relationship
	// resolved here carries the row's own stable handle, so the write pins
	// the bound instance rather than the pair's first edge.
	if ent, ok := op.resolveOuterEntity(a.TargetVar, evalRow); ok {
		v, err := a.Eval(evalRow)
		if err != nil {
			return err
		}
		if ent.isRel {
			if err := applyWholeEntityValueToEdge(
				op.mutator, a.TargetVar, ent.relSrcKey, ent.relDstKey, ent.relHandle, a.IsReplace, v,
			); err != nil {
				return err
			}
			return nil
		}
		if err := applyWholeEntityValueToNode(
			op.mutator, a.TargetVar, ent.nodeKey, a.IsReplace, v,
		); err != nil {
			return err
		}
		return nil
	}
	// a.TargetVar names no entity in scope — an unbound or null target. Skipped,
	// matching applyAction.
	return nil
}

// WithConstraints attaches a ConstraintRegistry and index.Manager for
// pre-write enforcement of every fresh node's created properties and of
// every ON CREATE / ON MATCH node property action — mirroring
// [Merge.WithConstraints] and [CreateNode.WithConstraints]. Both must be
// non-nil. Returns op for chaining.
func (op *MergePattern) WithConstraints(reg *ConstraintRegistry, mgr *index.Manager) *MergePattern {
	op.reg = reg
	op.mgr = mgr
	return op
}

// WithLeadingClause declares whether this MERGE is the LEADING clause of its
// query — that is, whether it has a driving clause at all. Pass true only when
// the plan has no preceding clause feeding the MERGE. The physical builder
// decides this from the logical plan (a nil IR child); the operator never infers
// it from its own runtime behaviour. Returns op for chaining.
//
// See [Merge.WithLeadingClause] for the openCypher rule this implements and the
// defect that made the distinction necessary (rmp #2512).
func (op *MergePattern) WithLeadingClause(leading bool) *MergePattern {
	op.leadingClause = leading
	return op
}

// Init initialises the operator and its child, and seeds the target graph's key
// sequence once per graph ([seedNodeKeySequence]), exactly as [CreateNode.Init]
// and [Merge.Init] do. Fresh-node keys minted here are kept clear of
// __cx_merge_<hex> keys replayed from an earlier process by [mintNodeKey]
// (rmp #3015), not by the seed.
func (op *MergePattern) Init(ctx context.Context) error {
	op.ctx = ctx
	op.matched = nil
	op.matchedIdx = 0
	op.created = false
	op.done = false
	op.firedOnce = false
	seedNodeKeySequence(op.mutator)
	return op.child.Init(ctx)
}

// Close closes the child operator.
func (op *MergePattern) Close() error { return op.child.Close() }

// Next drives one search-or-create cycle per input row, buffering multiple
// matches (Merge5-style multiplicity, generalised: a joint pattern can have
// more than one satisfying binding) so each is emitted as its own row.
// Mirrors [Merge.Next]'s buffering shape, including firing exactly once
// against an empty driving row when MergePattern is the leading clause
// (no preceding MATCH/WITH at all, as declared by
// [MergePattern.WithLeadingClause]).
func (op *MergePattern) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	for {
		if op.matchedIdx < len(op.matched) {
			*out = op.matched[op.matchedIdx]
			op.matchedIdx++
			return true, nil
		}
		if op.created {
			op.created = false
			*out = op.createdRow
			return true, nil
		}
		if op.done {
			return false, nil
		}
		childRow, ok, err := nextRow(op.child, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			// Child exhausted. Only the LEADING-clause shape — no driving clause
			// at all — fires against the empty row here; a driving clause that
			// produced no rows must produce no execution (rmp #2512). See
			// [Merge.Next] for the full reasoning.
			if op.leadingClause && !op.firedOnce {
				op.firedOnce = true
				op.done = true
				if err := op.runForRow(Row{}); err != nil {
					return false, err
				}
				continue
			}
			op.done = true
			return false, nil
		}
		op.firedOnce = true
		if err := op.runForRow(childRow); err != nil {
			return false, err
		}
	}
}

// runForRow executes one search-or-create cycle against childRow, buffering
// the resulting row(s) into op.matched or op.createdRow for Next to drain.
func (op *MergePattern) runForRow(childRow Row) error {
	op.matched = op.matched[:0]
	op.matchedIdx = 0
	op.created = false
	op.createdRow = nil

	if err := op.parseLazy(); err != nil {
		return err
	}

	// Evaluate every hop's effective inline relationship property set ONCE for
	// this driving row, so the search predicate and the create write share a
	// single evaluation (deterministic, and no per-frontier re-evaluation).
	if cap(op.hopPropsForRow) < len(op.hops) {
		op.hopPropsForRow = make([][]propLiteral, len(op.hops))
	} else {
		op.hopPropsForRow = op.hopPropsForRow[:len(op.hops)]
	}
	for i := range op.hops {
		if len(op.hops[i].reads) > 0 {
			// This hop's inline properties reference a fresh same-pattern node,
			// which is not bound until search/create binds it; evaluating here
			// (before any binding) would read null. It is evaluated per binding
			// on the search and create paths instead (#2024).
			op.hopPropsForRow[i] = nil
			continue
		}
		props, hpErr := op.effectiveHopProps(&op.hops[i], childRow)
		if hpErr != nil {
			return hpErr
		}
		op.hopPropsForRow[i] = props
	}
	// The same for the nodes: a value computed again for the create could differ from
	// the one the search looked for (rmp #3864).
	op.nodePropsForRow = append(op.nodePropsForRow[:0], make([][]propLiteral, len(op.nodes))...)
	for i := range op.nodes {
		if n := &op.nodes[i]; !n.bound && len(n.reads) == 0 {
			props, err := op.effectiveNodeProps(n, childRow)
			if err != nil {
				return err
			}
			op.nodePropsForRow[i] = props
		}
	}
	bindings, err := op.search(childRow)
	if err != nil {
		return fmt.Errorf("exec: MergePattern: search: %w", err)
	}
	if len(bindings) > 0 {
		for _, b := range bindings {
			row, err := op.emitRow(childRow, b)
			if err != nil {
				return err
			}
			if err := op.applyItems(b, row, op.onMatchActions, op.onMatchEvals, op.onMatchSetAll); err != nil {
				return err
			}
			op.matched = append(op.matched, row)
		}
		return nil
	}
	b, err := op.createChain(childRow)
	if err != nil {
		return fmt.Errorf("exec: MergePattern: create: %w", err)
	}
	row, err := op.emitRow(childRow, b)
	if err != nil {
		return err
	}
	if err := op.applyItems(b, row, op.onCreateActions, op.onCreateEvals, op.onCreateSetAll); err != nil {
		return err
	}
	op.created = true
	op.createdRow = row
	return nil
}

// parseLazy parses every node's inline property map and every hop's inline
// relationship property map exactly once (cached on first call).
func (op *MergePattern) parseLazy() error {
	for i := range op.nodes {
		n := &op.nodes[i]
		if n.parsed {
			continue
		}
		if !isNilPropMap(n.propsMap) {
			props, err := propMapDeferred(n.propsMap)
			if err != nil {
				return fmt.Errorf("parse node %q properties %q: %w", n.varName, propMapText(n.propsMap), err)
			}
			n.props = props
		}
		n.parsed = true
	}
	for i := range op.hops {
		h := &op.hops[i]
		if h.parsed {
			continue
		}
		if !isNilPropMap(h.relPropsMap) {
			props, err := propMapDeferred(h.relPropsMap)
			if err != nil {
				return fmt.Errorf("parse relationship properties %q: %w", propMapText(h.relPropsMap), err)
			}
			h.relProps = props
		}
		h.parsed = true
	}
	return nil
}

// bindingSlot is one chain position of a [binding]: the position's NodeID and,
// for every position after the first, the relationship instance of the hop
// that reaches it from the previous position — its stable handle (0 for a slot
// stamped without one) and whether it is stored from the previous position to
// this one (fwd) or the other way round.
type bindingSlot struct {
	node   graph.NodeID
	handle uint64
	fwd    bool
}

// binding is one complete joint solution: one slot per chain position, so the
// hop connecting positions i and i+1 is described by slot i+1.
type binding []bindingSlot

// hopStorageOrder returns the chain-position indices, in EDGE-STORAGE order, of
// the relationship instance bound for hop i.
func (b binding) hopStorageOrder(i int) (srcIdx, dstIdx int) {
	if b[i+1].fwd {
		return i, i + 1
	}
	return i + 1, i
}

// reusesRelationship reports whether candidate c, extending b from the node
// fromID, binds a relationship instance an earlier hop of b already bound.
// A MERGE pattern matches as MATCH does, so its relationships are pairwise
// distinct (openCypher 9, relationship isomorphism). A cyclic pattern makes
// the reuse reachable: `(a)-[:R]->(b)-[:R]->(a)` against one self-loop on a
// node carrying both labels would otherwise match the loop twice (rmp #3209).
// An instance is identified by its stored endpoints and its handle; a handle
// of 0 carries no identity and is never treated as a reuse.
func (b binding) reusesRelationship(fromID graph.NodeID, c hopCandidate) bool {
	if c.handle == 0 {
		return false
	}
	src, dst := fromID, c.node
	if !c.fwd {
		src, dst = dst, src
	}
	for i := 0; i+1 < len(b); i++ {
		if b[i+1].handle != c.handle {
			continue
		}
		s, d := b.hopStorageOrder(i)
		if b[s].node == src && b[d].node == dst {
			return true
		}
	}
	return false
}

// hopHandle returns the stable handle of the relationship instance bound for
// hop i — the single identity every write and every emitted value for that hop
// uses, because the read path routes a bound relationship's properties by
// handle. 0 means the instance carries no handle: callers then use the per-pair
// store only.
func (b binding) hopHandle(i int) uint64 { return b[i+1].handle }

// hopCandidate is one way to extend a partial binding across a hop: the target
// NodeID and the relationship instance that reaches it.
type hopCandidate struct {
	node   graph.NodeID
	handle uint64
	fwd    bool
}

// nodeProps returns the property set of position i against the binding evalRow holds, or
// the one of the driving row when the map reads no node of the pattern.
func (op *MergePattern) nodeProps(i int, evalRow Row) ([]propLiteral, error) {
	if n := &op.nodes[i]; len(n.reads) > 0 {
		return op.effectiveNodeProps(n, evalRow)
	}
	return op.nodePropsForRow[i], nil
}

// readsBeyond reports whether reads holds a position after last, which a binding of
// the positions up to last does not have.
func readsBeyond(reads []int, last int) bool {
	for _, p := range reads {
		if p > last {
			return true
		}
	}
	return false
}

// searchNodeProps is [MergePattern.nodeProps] while the positions up to i are bound:
// the literal entries alone when the map reads a later one, for
// [MergePattern.satisfiesLateMaps] to complete.
func (op *MergePattern) searchNodeProps(i int, evalRow Row) ([]propLiteral, error) {
	if readsBeyond(op.nodes[i].reads, i) {
		return op.nodes[i].props, nil
	}
	return op.nodeProps(i, evalRow)
}

// satisfiesLateMaps reports whether the complete binding b satisfies the property maps
// that read a position to their right, which the search could not evaluate on its way
// (rmp #3865).
func (op *MergePattern) satisfiesLateMaps(childRow Row, b binding) (bool, error) {
	var evalRow Row
	row := func() Row {
		if evalRow == nil {
			evalRow = op.bindingEvalRow(childRow, b, len(b))
		}
		return evalRow
	}
	for i := range op.nodes {
		if !readsBeyond(op.nodes[i].reads, i) {
			continue
		}
		props, err := op.nodeProps(i, row())
		if err != nil {
			return false, err
		}
		key, ok := op.mutator.ResolveNodeLabel(b[i].node)
		if !ok || !nodeMatchesAllPropertiesInTx(op.mutator, key, props) {
			return false, nil
		}
	}
	for i := range op.hops {
		if !readsBeyond(op.hops[i].reads, i) {
			continue
		}
		props, err := op.effectiveHopProps(&op.hops[i], row())
		if err != nil {
			return false, err
		}
		s, d := b.hopStorageOrder(i)
		src, okS := op.mutator.ResolveNodeLabel(b[s].node)
		dst, okD := op.mutator.ResolveNodeLabel(b[d].node)
		if !okS || !okD || !nodeMatchesAllProperties(props, relInstanceProps(op.mutator, src, dst, b.hopHandle(i))) {
			return false, nil
		}
	}
	return true, nil
}

// search returns every complete joint binding of the chain against the live
// graph, honouring childRow's bound-column values. Returns an empty slice
// (not an error) when no joint solution exists.
func (op *MergePattern) search(childRow Row) ([]binding, error) {
	first := &op.nodes[0]
	var frontier []binding
	if first.bound {
		id, _, ok, err := op.resolveBound(childRow, first)
		if err != nil {
			return nil, err
		}
		if !ok {
			// A null-bound leading position (e.g. from an OPTIONAL MATCH
			// that found nothing) cannot search or create — openCypher
			// treats a MERGE pattern referencing a null-bound entity as a
			// runtime error rather than a silent no-op, since it can
			// neither be matched against nor safely created.
			return nil, fmt.Errorf("exec: MergePattern: bound variable %q is null", first.varName)
		}
		frontier = []binding{{{node: id}}}
	} else {
		firstProps, epErr := op.searchNodeProps(0, childRow)
		if epErr != nil {
			return nil, epErr
		}
		rows, err := searchMergeNodes(op.ctx, op.mutator, op.labelSrc, nil, first.labels, firstProps)
		if err != nil {
			return nil, err
		}
		frontier = make([]binding, 0, len(rows))
		for _, r := range rows {
			id, ok := nodeIDFromValue(r[0])
			if !ok {
				continue
			}
			frontier = append(frontier, binding{{node: id}})
		}
	}

	for hopIdx := range op.hops {
		if len(frontier) == 0 {
			return nil, nil
		}
		hop := &op.hops[hopIdx]
		target := &op.nodes[hopIdx+1]
		next := make([]binding, 0, len(frontier))
		for _, b := range frontier {
			fromID := b[len(b)-1].node
			fromKey, ok := op.mutator.ResolveNodeLabel(fromID)
			if !ok {
				continue
			}
			// Widen the row with the nodes bound so far so the target's inline
			// properties can reference an earlier same-pattern node (#2024).
			evalRow := op.bindingEvalRow(childRow, b, len(b))
			hopProps := op.hopPropsForRow[hopIdx]
			switch {
			case readsBeyond(hop.reads, hopIdx):
				// The map reads a node this binding does not have yet.
				hopProps = hop.relProps
			case len(hop.reads) > 0:
				// The hop's inline properties reference an earlier same-pattern
				// node; evaluate them against this binding rather than the
				// once-per-row precomputation (which cannot see the binding).
				hp, hpErr := op.effectiveHopProps(&op.hops[hopIdx], evalRow)
				if hpErr != nil {
					return nil, hpErr
				}
				hopProps = hp
			}
			var cands []hopCandidate
			var err error
			if target.aliasOf > 0 {
				// The target repeats an earlier position of this binding: the
				// only admissible node is the one bound there (rmp #3209).
				cands, err = op.aliasCandidates(b[target.aliasOf-1].node, fromKey, hop, hopIdx+1, evalRow, hopProps)
			} else {
				cands, err = op.expandCandidates(fromKey, hop, hopIdx+1, evalRow, hopProps)
			}
			if err != nil {
				return nil, err
			}
			for _, c := range cands {
				if b.reusesRelationship(fromID, c) {
					continue
				}
				extended := make(binding, len(b), len(b)+1)
				copy(extended, b)
				next = append(next, append(extended, bindingSlot(c)))
			}
		}
		frontier = next
	}
	if !op.hasLateMaps() {
		return frontier, nil
	}
	kept := frontier[:0]
	for _, b := range frontier {
		ok, err := op.satisfiesLateMaps(childRow, b)
		if err != nil {
			return nil, err
		}
		if ok {
			kept = append(kept, b)
		}
	}
	return kept, nil
}

// hasLateMaps reports whether [MergePattern.satisfiesLateMaps] has a map to evaluate.
func (op *MergePattern) hasLateMaps() bool {
	for i := range op.nodes {
		if readsBeyond(op.nodes[i].reads, i) {
			return true
		}
	}
	for i := range op.hops {
		if readsBeyond(op.hops[i].reads, i) {
			return true
		}
	}
	return false
}

// aliasCandidates is [MergePattern.expandCandidates] for a target position that
// repeats an earlier position of the binding: it yields the hop's instances
// from fromKey to that already-bound node, provided the node also satisfies
// the repeated position's own labels and properties.
func (op *MergePattern) aliasCandidates(id graph.NodeID, fromKey string, hop *mergePatternHop, position int, evalRow Row, hopProps []propLiteral) ([]hopCandidate, error) {
	target := &op.nodes[position]
	key, ok := op.mutator.ResolveNodeLabel(id)
	if !ok {
		return nil, nil
	}
	if !nodeMatchesAllLabels(target.labels, labelsInTx(op.mutator, key)) {
		return nil, nil
	}
	props, err := op.searchNodeProps(position, evalRow)
	if err != nil {
		return nil, err
	}
	if !nodeMatchesAllPropertiesInTx(op.mutator, key, props) {
		return nil, nil
	}
	return op.appendHopInstances(nil, fromKey, key, id, hop, hopProps), nil
}

// expandCandidates returns one candidate per relationship instance that
// satisfies hop from fromKey and reaches a node satisfying target's predicate
// (an exact-value filter when target is bound, a label/property filter when
// fresh). Parallel matching relationships to one node yield one candidate each
// (rmp #1875), each carrying its own instance (rmp #2939).
func (op *MergePattern) expandCandidates(fromKey string, hop *mergePatternHop, position int, childRow Row, hopProps []propLiteral) ([]hopCandidate, error) {
	target := &op.nodes[position]
	// hopProps is the hop's effective inline relationship property predicate for
	// THIS driving row (literals merged with any non-literal per-row values,
	// e.g. `{kind: row.pk}`), pre-computed once per row by runForRow, so the
	// search matches on the evaluated value exactly as the created edge will
	// carry it.
	if target.bound {
		id, key, ok, err := op.resolveBound(childRow, target)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("exec: MergePattern: bound variable %q is null", target.varName)
		}
		return op.appendHopInstances(nil, fromKey, key, id, hop, hopProps), nil
	}

	targetProps, tpErr := op.searchNodeProps(position, childRow)
	if tpErr != nil {
		return nil, tpErr
	}
	var out []hopCandidate
	seen := map[string]struct{}{}
	tryNeighbour := func(candKey string) {
		if _, dup := seen[candKey]; dup {
			return
		}
		seen[candKey] = struct{}{}
		if !nodeMatchesAllLabels(target.labels, labelsInTx(op.mutator, candKey)) {
			return
		}
		if !nodeMatchesAllPropertiesInTx(op.mutator, candKey, targetProps) {
			return
		}
		id, ok := op.mutator.ResolveNodeID(candKey)
		if !ok {
			return
		}
		out = op.appendHopInstances(out, fromKey, candKey, id, hop, hopProps)
	}

	checkForward, checkReverse := hop.directions()
	if checkForward {
		for _, n := range op.mutator.OutNeighbours(fromKey) {
			tryNeighbour(n)
		}
	}
	if checkReverse {
		for _, n := range op.mutator.InNeighbours(fromKey) {
			tryNeighbour(n)
		}
		// InNeighbours leaves self-loops out, and OutNeighbours lists them only
		// when the hop also admits the forward direction. Two node positions may
		// bind one node, as in MATCH (rmp #3781).
		if !checkForward {
			tryNeighbour(fromKey)
		}
	}
	return out, nil
}

// appendHopInstances appends one candidate reaching toID for every stored
// relationship instance between fromKey and toKey, in the hop's permitted
// direction(s), whose own type and properties satisfy the hop. A self-loop,
// which both directions list, is visited once: the reverse order is skipped
// when it is the forward order already read. Storage is directed (rmp #3072),
// so no other instance is listed by both orders.
func (op *MergePattern) appendHopInstances(out []hopCandidate, fromKey, toKey string, toID graph.NodeID, hop *mergePatternHop, hopProps []propLiteral) []hopCandidate {
	checkForward, checkReverse := hop.directions()
	if checkForward {
		out = op.appendDirectedInstances(out, fromKey, toKey, toID, true, hop, hopProps)
	}
	if checkReverse && (fromKey != toKey || !checkForward) {
		out = op.appendDirectedInstances(out, toKey, fromKey, toID, false, hop, hopProps)
	}
	return out
}

// appendDirectedInstances is [MergePattern.appendHopInstances] for the stored
// order (src, dst). fwd records whether that order runs from the hop's source
// position to its target.
func (op *MergePattern) appendDirectedInstances(out []hopCandidate, src, dst string, toID graph.NodeID, fwd bool, hop *mergePatternHop, hopProps []propLiteral) []hopCandidate {
	if op.handleBuf == nil {
		op.handleBuf = op.handleArr[:0]
	}
	op.handleBuf = op.mutator.EdgeHandles(src, dst, op.handleBuf[:0])
	for _, h := range op.handleBuf {
		if !relInstanceHasType(op.mutator, src, dst, h, hop.relType) {
			continue
		}
		if len(hopProps) > 0 && !nodeMatchesAllProperties(hopProps, relInstanceProps(op.mutator, src, dst, h)) {
			continue
		}
		out = append(out, hopCandidate{node: toID, handle: h, fwd: fwd})
	}
	return out
}

// resolveBound reads a bound chain position's NodeID from childRow, and
// resolves its string key. ok is false for a null value (e.g. an unmatched
// OPTIONAL MATCH endpoint).
func (op *MergePattern) resolveBound(childRow Row, n *mergePatternNode) (graph.NodeID, string, bool, error) {
	if n.col < 0 || n.col >= len(childRow) {
		return 0, "", false, nil
	}
	id, ok := nodeIDFromValue(childRow[n.col])
	if !ok {
		return 0, "", false, nil
	}
	key, ok := op.mutator.ResolveNodeLabel(id)
	if !ok {
		return 0, "", false, fmt.Errorf("unresolved bound NodeID %d for %q", id, n.varName)
	}
	return id, key, true, nil
}

// createChain creates every fresh node and every hop's relationship, in
// chain order, and returns the complete binding. Never reuses an existing
// node for any position — by construction this is only called after search
// has already established that no joint match exists for the whole pattern.
func (op *MergePattern) createChain(childRow Row) (binding, error) {
	b := make(binding, len(op.nodes))
	keys := make([]string, len(op.nodes))
	for i := range op.hops {
		// The created instance is stored in the hop's declared order.
		b[i+1].fwd = !op.hops[i].reversed
	}
	for i := range op.nodes {
		n := &op.nodes[i]
		if n.bound {
			id, key, ok, err := op.resolveBound(childRow, n)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("bound variable %q is null", n.varName)
			}
			b[i].node, keys[i] = id, key
			continue
		}
		var key string
		if n.aliasOf > 0 {
			// A repeated position reuses the node created at its first
			// occurrence; only its own labels and properties are added below.
			key = keys[n.aliasOf-1]
		} else {
			key = op.freshNodeKey()
			if _, err := op.mutator.AddNode(key); err != nil {
				return nil, fmt.Errorf("AddNode %q: %w", n.varName, err)
			}
		}
		for _, lbl := range n.labels {
			if err := op.mutator.SetNodeLabel(key, lbl); err != nil {
				return nil, fmt.Errorf("SetNodeLabel %q: %w", n.varName, err)
			}
		}
		id, ok := op.mutator.ResolveNodeID(key)
		if !ok {
			return nil, fmt.Errorf("freshly created node %q did not resolve", n.varName)
		}
		b[i].node, keys[i] = id, key
	}
	if err := op.setNodeProps(childRow, b, keys); err != nil {
		return nil, err
	}
	for i := range op.hops {
		hop := &op.hops[i]
		srcIdx, dstIdx := hop.storageOrder(i)
		srcKey, dstKey := keys[srcIdx], keys[dstIdx]
		_, _, handle, err := addEdgeTyped(op.mutator, srcKey, dstKey, 0, hop.relType)
		if err != nil {
			return nil, fmt.Errorf("AddEdge: %w", err)
		}
		// Publish the created instance's identity in the binding, so the
		// emitted value, the ON CREATE actions and any later standalone SET all
		// name the edge whose by-handle metadata is written just below — in a
		// multigraph NOT the pair's first slot whenever the pattern added a
		// parallel hop over an already-connected bound pair.
		b[i+1].handle = handle
		if hop.relType != "" {
			if err := op.mutator.SetEdgeLabel(srcKey, dstKey, hop.relType); err != nil {
				return binding{}, err
			}
			if err := op.mutator.SetEdgeLabelByHandle(srcKey, dstKey, handle, hop.relType); err != nil {
				return binding{}, err
			}
		}
		// Write the hop's effective inline properties for THIS driving row
		// (literals merged with any non-literal per-row values, e.g.
		// `{kind: row.pk}`) — the SAME set the search predicate matched on,
		// computed once per driving row by runForRow (op.hopPropsForRow), so a
		// non-deterministic value is stored identically to how it was searched.
		hopProps := op.hopPropsForRow[i]
		if len(hop.reads) > 0 {
			// The hop's inline properties reference a same-pattern node
			// (e.g. `(a)-[:R {k: a.id}]->(b)`); evaluate them against the created
			// binding so the stored value matches the search predicate (#2024).
			hp, hpErr := op.effectiveHopProps(hop, op.bindingEvalRow(childRow, b, len(op.nodes)))
			if hpErr != nil {
				return nil, hpErr
			}
			hopProps = hp
		}
		// Written to the new relationship's own slot only (rmp #3137).
		for _, p := range hopProps {
			if err := op.mutator.SetEdgePropertyByHandle(srcKey, dstKey, handle, p.key, p.value); err != nil {
				return nil, fmt.Errorf("SetEdgePropertyByHandle %s: %w", p.key, err)
			}
		}
	}
	return b, nil
}

// setNodeProps writes the properties of the fresh nodes of b, whose nodes all exist: of
// every position after those its map reads, wherever they stand (rmp #3865).
func (op *MergePattern) setNodeProps(childRow Row, b binding, keys []string) error {
	done := make([]bool, len(op.nodes))
	var set func(i int) error
	set = func(i int) error {
		n := &op.nodes[i]
		if done[i] || n.bound {
			return nil
		}
		done[i] = true
		for _, j := range n.reads {
			if err := set(j); err != nil {
				return err
			}
		}
		props := op.nodePropsForRow[i]
		if len(n.reads) > 0 {
			var err error
			if props, err = op.effectiveNodeProps(n, op.bindingEvalRow(childRow, b, len(b))); err != nil {
				return err
			}
		}
		for _, p := range props {
			// Reserved inside SetNodeProperty (rmp #2358); the labels are attached
			// before this loop, so the reservation sees the full label set.
			if err := op.mutator.SetNodeProperty(keys[i], p.key, p.value); err != nil {
				if isConstraintViolation(err) {
					// Marked when it is the concurrent-MERGE creation race (rmp #2987).
					return classifyMergeUniqueViolation(op.ctx, op.mutator, op.labelSrc, nil, n.labels, p, err)
				}
				return fmt.Errorf("SetNodeProperty %q.%s: %w", n.varName, p.key, err)
			}
		}
		return nil
	}
	for i := range op.nodes {
		if err := set(i); err != nil {
			return err
		}
	}
	return nil
}

// freshNodeKey mints a synthetic node key from the same process-wide counter
// [CreateNode]/[Merge] use, with the same "merge_" infix so the
// [parseSynthKeySuffix] recovery re-seed scan recognises it without any
// changes there, and that op.mutator's graph does not hold (see
// [mintNodeKey]).
func (op *MergePattern) freshNodeKey() string {
	return mintNodeKey(op.mutator, mergeKeyInfix)
}

// emitRow extends childRow with every chain position's binding (fresh
// positions only — a bound position's column already carries its value)
// and every named hop's RelationshipValue.
func (op *MergePattern) emitRow(childRow Row, b binding) (Row, error) {
	width := len(childRow)
	for i := range op.nodes {
		if op.nodes[i].outCol >= width {
			width = op.nodes[i].outCol + 1
		}
	}
	for i := range op.hops {
		if op.hops[i].relCol >= width {
			width = op.hops[i].relCol + 1
		}
	}
	row := make(Row, width)
	copy(row, childRow)
	for i := range op.nodes {
		n := &op.nodes[i]
		if n.bound || n.outCol < 0 {
			continue
		}
		row[n.outCol] = expr.IntegerValue(int64(b[i].node))
	}
	for i := range op.hops {
		hop := &op.hops[i]
		if hop.relCol < 0 {
			continue
		}
		srcIdx, dstIdx := b.hopStorageOrder(i)
		srcKey, ok1 := op.mutator.ResolveNodeLabel(b[srcIdx].node)
		dstKey, ok2 := op.mutator.ResolveNodeLabel(b[dstIdx].node)
		if !ok1 || !ok2 {
			continue
		}
		handle := b.hopHandle(i)
		// The instance's OWN properties: the pair's coalesced map folds every
		// parallel sibling's properties into one (rmp #2939).
		relProps := exprMapFromLPGProps(relInstanceProps(op.mutator, srcKey, dstKey, handle))
		// ID is the hop's STABLE PER-EDGE HANDLE, taken from the binding the
		// ON CREATE / ON MATCH arms also write through, so the
		// emitted binding names exactly the instance this operator's own
		// writes landed on. It used to be a synthetic `src<<32|dst` packing,
		// which every consumer of a post-projection relationship binding then
		// read AS a handle (set.go, set_all.go, remove.go): a standalone
		// `SET r.k` after the MERGE mirrored into an orphan by-handle entry
		// that no read consults, and `id(r)` disagreed with MATCH (rmp #2705).
		row[hop.relCol] = expr.RelationshipValue{
			ID:         handle,
			StartID:    uint64(b[srcIdx].node),
			EndID:      uint64(b[dstIdx].node),
			Type:       hop.relType,
			Properties: relProps,
		}
	}
	return row, nil
}

// applyItems applies one ON CREATE / ON MATCH list to the binding b in source
// order — the per-property and label items and the whole-entity items
// interleaved by position ([applyMergeItemsInOrder]) — and refreshes the
// written entity's value in row after EACH item, so a later item of the same
// list reads every earlier item's write (rmp #2953). The refresh used to run
// once, after the whole list: `ON MATCH SET e.a = 1, e.b = e.a + 1` then read
// e.a from the pre-action snapshot and stored nothing for e.b. A chain hop's
// relationship is refreshed by [MergePattern.refreshRelValues]; an entity bound
// by a preceding clause by [refreshRowEntityValue]; a chain node is emitted as
// a NodeID and read live.
func (op *MergePattern) applyItems(b binding, row Row, actions []mergeAction, evals map[string]ValueEvalFn, setAll []MergeSetAllAction) error {
	return applyMergeItemsInOrder(actions, setAll,
		func(a *mergeAction) error {
			if err := op.checkTarget.check(a.nodeVar, row); err != nil {
				return err
			}
			if err := op.applyAction(b, row, a, evals); err != nil {
				return err
			}
			op.refreshWritten(row, b, a.nodeVar)
			return nil
		},
		func(a MergeSetAllAction) error {
			if err := op.checkTarget.check(a.TargetVar, row); err != nil {
				return err
			}
			if err := op.applySetAllAction(b, row, a); err != nil {
				return err
			}
			op.refreshWritten(row, b, a.TargetVar)
			return nil
		},
	)
}

// refreshWritten refreshes the value row holds for varName after an item wrote
// to it; see [MergePattern.applyItems].
func (op *MergePattern) refreshWritten(row Row, b binding, varName string) {
	if _, isNode := op.nodeIndexByVar(varName); isNode {
		return
	}
	if _, isHop := op.hopIndexByRelVar(varName); isHop {
		op.refreshRelValues(row, b)
		return
	}
	refreshRowEntityValue(op.mutator, op.rowScope, varName, row)
}

// refreshRelValues re-reads, by handle, the properties of every named hop's
// relationship value in row after an ON CREATE / ON MATCH item has written to
// one ([MergePattern.applyItems]). [MergePattern.emitRow] builds the row BEFORE
// the actions — the actions' evaluators read the entities through it — so
// without this refresh the row carried the pre-action snapshot and `ON MATCH
// SET e.m = 4 RETURN e.m` returned the old value (rmp #2951). Node positions need no refresh: they are
// emitted as NodeIDs and read live.
func (op *MergePattern) refreshRelValues(row Row, b binding) {
	for i := range op.hops {
		hop := &op.hops[i]
		if hop.relCol < 0 || hop.relCol >= len(row) {
			continue
		}
		rel, ok := row[hop.relCol].(expr.RelationshipValue)
		if !ok {
			continue
		}
		srcIdx, dstIdx := b.hopStorageOrder(i)
		srcKey, ok1 := op.mutator.ResolveNodeLabel(b[srcIdx].node)
		dstKey, ok2 := op.mutator.ResolveNodeLabel(b[dstIdx].node)
		if !ok1 || !ok2 {
			continue
		}
		rel.Properties = exprMapFromLPGProps(relInstanceProps(op.mutator, srcKey, dstKey, b.hopHandle(i)))
		row[hop.relCol] = rel
	}
}

// bindingEvalRow builds the row a fresh position's inline property map is
// evaluated against so it can reference an EARLIER same-pattern node bound to
// its left (e.g. `(a {id:1})-[:R]->(b {k: a.id})` — b.k reads a). It widens
// childRow to the full pattern width and sets the first nBound fresh node
// positions to their NodeID at their output column; positions not yet bound
// stay null, matching CREATE's left-to-right resolution. A bound position's
// value already rides along in childRow (copied through). #2024.
func (op *MergePattern) bindingEvalRow(childRow Row, b binding, nBound int) Row {
	width := len(childRow)
	for i := range op.nodes {
		if op.nodes[i].outCol >= width {
			width = op.nodes[i].outCol + 1
		}
	}
	row := make(Row, width)
	copy(row, childRow)
	for i := 0; i < nBound && i < len(op.nodes) && i < len(b); i++ {
		n := &op.nodes[i]
		if n.bound || n.outCol < 0 || n.outCol >= width {
			continue
		}
		row[n.outCol] = expr.IntegerValue(int64(b[i].node))
	}
	return row
}

// applyAction applies one pre-parsed ON CREATE / ON MATCH action to
// whichever chain entity its nodeVar names — a fresh or bound node position,
// or a hop's relationship variable — resolved against b.
// evalRow is the schema-consistent row emitted for this binding (nodes as
// IntegerValue at their output columns, relationships as RelationshipValue at
// theirs); it feeds the per-row RHS evaluators in evals so an expression
// action such as `ON MATCH SET n.num = n.num + 1` reads the entity's current
// value instead of being dropped as a literal-parse failure (#1965).
func (op *MergePattern) applyAction(b binding, evalRow Row, act *mergeAction, evals map[string]ValueEvalFn) error {
	if idx, ok := op.nodeIndexByVar(act.nodeVar); ok {
		key, ok := op.mutator.ResolveNodeLabel(b[idx].node)
		if !ok {
			return nil
		}
		if err := op.applyNodeAction(key, act, evalRow, evals); err != nil {
			return err
		}
		return nil
	}
	if hopIdx, ok := op.hopIndexByRelVar(act.nodeVar); ok {
		srcIdx, dstIdx := b.hopStorageOrder(hopIdx)
		srcKey, ok1 := op.mutator.ResolveNodeLabel(b[srcIdx].node)
		dstKey, ok2 := op.mutator.ResolveNodeLabel(b[dstIdx].node)
		if !ok1 || !ok2 {
			return nil
		}
		handle := b.hopHandle(hopIdx)
		if err := op.applyRelAction(srcKey, dstKey, handle, act, evalRow, evals); err != nil {
			return err
		}
		return nil
	}
	// Not a chain variable: a node or relationship bound by a preceding clause
	// is still a legitimate target, and skipping it lost the write silently
	// (rmp #2511). A relationship resolved here carries the row's own
	// stable handle, so the write pins the bound instance.
	if ent, ok := op.resolveOuterEntity(act.nodeVar, evalRow); ok {
		if ent.isRel {
			if err := op.applyRelAction(ent.relSrcKey, ent.relDstKey, ent.relHandle, act, evalRow, evals); err != nil {
				return err
			}
			return nil
		}
		if err := op.applyNodeAction(ent.nodeKey, act, evalRow, evals); err != nil {
			return err
		}
		return nil
	}
	// act.nodeVar names no entity in scope — parseMergeActions only recognises
	// the `var.key = value` and `var:Label` shapes, so an unbound, null, or
	// unrecognised target is simply not one this operator can apply; skip
	// rather than error, matching Merge's own tolerant behaviour.
	return nil
}

// nodeIndexByVar returns the chain position index whose variable name
// matches v, if any.
func (op *MergePattern) nodeIndexByVar(v string) (int, bool) {
	for i := range op.nodes {
		if op.nodes[i].varName == v {
			return i, true
		}
	}
	return -1, false
}

// hopIndexByRelVar returns the hop index whose relationship variable name
// matches v, if any.
func (op *MergePattern) hopIndexByRelVar(v string) (int, bool) {
	for i := range op.hops {
		if op.hops[i].relVar != "" && op.hops[i].relVar == v {
			return i, true
		}
	}
	return -1, false
}

// applyNodeAction applies one mergeAction (a property write or a label-set)
// to the node identified by key. evalRow / evals feed the per-row RHS
// evaluator for a non-literal expression (#1965); see [MergePattern.applyAction].
func (op *MergePattern) applyNodeAction(key string, act *mergeAction, evalRow Row, evals map[string]ValueEvalFn) error {
	if len(act.setLabels) > 0 {
		// Attaching a label puts the node under every UNIQUE constraint declared
		// on that label, so reserve before writing — see
		// cypher/exec/label_constraints.go. The pattern-MERGE action path is a
		// distinct label-write site from both the SetLabels operator and the
		// single-node MERGE action, and all three need the same enforcement or the
		// duplicate simply commits through whichever one was left out (rmp #2352).
		for _, lbl := range act.setLabels {
			// Reserved inside SetNodeLabel, at the mutator choke point (rmp #2358).
			if err := op.mutator.SetNodeLabel(key, lbl); err != nil {
				if isConstraintViolation(err) {
					return err
				}
				return fmt.Errorf("exec: MergePattern: SetNodeLabel: %w", err)
			}
		}
		return nil
	}
	v, parseErr := parsePropValue(act.value)
	if parseErr != nil {
		remove, resolved, val, evalErr := op.resolveNonLiteral(act, parseErr, evalRow, evals)
		if evalErr != nil {
			return evalErr
		}
		if remove {
			// SET x.k = null (literal or expression→null) removes the property;
			// DelNodeProperty releases its old constrained value, so a UNIQUE slot
			// is not leaked as a phantom reservation (#1904, rmp #2358).
			if err := op.mutator.DelNodeProperty(key, act.key); err != nil {
				return err
			}
			return nil
		}
		if !resolved {
			// Non-literal RHS with no evaluator, or an evaluator no-op (eval
			// error / unstorable type — matching regular SET): no write.
			return nil
		}
		v = val
	}
	// Released-then-reserved inside SetNodeProperty (rmp #2358), which is what stops
	// the replaced value leaking as a permanent phantom reservation (#1904) and an
	// idempotent self-set being rejected as its own duplicate.
	if err := op.mutator.SetNodeProperty(key, act.key, v); err != nil {
		if isConstraintViolation(err) {
			return err
		}
		return fmt.Errorf("exec: MergePattern: SetNodeProperty: %w", err)
	}
	return nil
}

// applyRelAction applies one mergeAction to the relationship instance pinned by
// (srcKey, dstKey, handle), where handle is 0 when no stable per-edge identity is
// available. The caller resolves the handle because the two call sites know
// different things: the chain-hop arm has only the resolved node pair, while an
// outer relationship target carries its own handle in the row (rmp #2511).
// Only the single-property write and label-set shapes are handled here; the
// whole-entity forms travel [MergePattern.applySetAllAction].
func (op *MergePattern) applyRelAction(srcKey, dstKey string, handle uint64, act *mergeAction, evalRow Row, evals map[string]ValueEvalFn) error {
	if len(act.setLabels) > 0 {
		// A relationship has no labels beyond its single type; SET r:Foo
		// is rejected at compile time (sema), so this shape cannot occur
		// for a relationship target. Defensive no-op.
		return nil
	}
	v, parseErr := parsePropValue(act.value)
	if parseErr != nil {
		remove, resolved, val, evalErr := op.resolveNonLiteral(act, parseErr, evalRow, evals)
		if evalErr != nil {
			return evalErr
		}
		if remove {
			// The merge-bound instance alone; -properties is gated on its own
			// cells (#2501, rmp #3137).
			return delRelPropByHandleOrPair(op.mutator, srcKey, dstKey, handle, act.key)
		}
		if !resolved {
			return nil
		}
		v = val
	}
	if err := setRelPropByHandleOrPair(op.mutator, srcKey, dstKey, handle, act.key, v); err != nil {
		return fmt.Errorf("exec: MergePattern: SetEdgeProperty: %w", err)
	}
	return nil
}

// resolveNonLiteral handles a MergePattern property-set action whose RHS did
// not parse as a literal. Its four results answer, in order:
//   - remove: the RHS is a literal null or evaluates to null → the caller
//     removes the property (openCypher SET-to-null semantics);
//   - resolved (with val): a registered per-row evaluator produced a value;
//   - neither, nil err: an evaluator no-op (eval error / unstorable type —
//     matching how the regular SET operator degrades);
//   - neither, non-nil err: a non-literal RHS with NO registered evaluator,
//     which returns the original parse error to preserve this operator's prior
//     fail-stop behaviour (it never silently dropped such an action). Every
//     genuine non-literal action is wired with an evaluator by the physical
//     builder, so the error branch is defensive only.
func (op *MergePattern) resolveNonLiteral(act *mergeAction, parseErr error, evalRow Row, evals map[string]ValueEvalFn) (remove, resolved bool, val lpg.PropertyValue, err error) {
	if isNullPropertyValueErr(parseErr) {
		return true, false, lpg.PropertyValue{}, nil
	}
	if isInvalidPropertyValueErr(parseErr) {
		// An unstorable literal (a nested collection, or a list with a null
		// element) is refused, never deferred (rmp #2941).
		return false, false, lpg.PropertyValue{}, parseErr
	}
	fn, has := evals[MergeActionEvalKey(act.ord, act.nodeVar, act.key)]
	if !has {
		return false, false, lpg.PropertyValue{}, fmt.Errorf("exec: MergePattern: parse value %q: %w", act.value, parseErr)
	}
	v, isNull, hasValue, evalErr := fn(evalRow)
	if evalErr != nil {
		return false, false, lpg.PropertyValue{}, evalErr
	}
	if isNull {
		return true, false, lpg.PropertyValue{}, nil
	}
	if !hasValue {
		return false, false, lpg.PropertyValue{}, nil
	}
	return false, true, v, nil
}

// isNullPropertyValueErr reports whether err is the sentinel ErrPropertyValueIsNull.
func isNullPropertyValueErr(err error) bool {
	return errors.Is(err, ErrPropertyValueIsNull)
}
