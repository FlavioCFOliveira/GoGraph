package exec

// merge.go — Merge write operator (task-275).
//
// Merge implements the Cypher MERGE semantics:
//
//  1. Execute the search sub-plan (produced by the IR) to check whether the
//     pattern already exists.
//  2. If at least one row is found → "ON MATCH" branch: apply on-match
//     property mutations to every matched row.
//  3. If no row is found → "ON CREATE" branch: create the node (using the
//     graphMutator), then apply on-create property mutations.
//
// In the current IR, on-create and on-match actions are opaque SET-item
// strings of the form `n.key = "value"`. They are parsed as single-property
// SET operations.
//
// # Concurrency
//
// Merge is NOT safe for concurrent use: one operator tree is driven by one
// goroutine.
//
// It used to claim more — that a "single-writer guarantee" stopped two MERGE
// statements racing on the same graph. That guarantee was the engine's writer
// mutex and the store's capacity-one semaphore, and rmp #2306 retired both.
//
// The search-then-create sequence is therefore NOT atomic against another writer:
// two concurrent MERGE statements on the same pattern can both find no match and
// both create, because two CREATEs of two distinct new nodes are not a
// write-write conflict and MVCC has nothing to arbitrate. Measured at eight
// duplicates from eight writers
// (cypher.TestConcurrentMerge_WithoutAConstraintMayCreateDuplicates).
//
// That is the documented behaviour rather than a defect, and it matches Neo4j,
// which requires a uniqueness constraint for the same structural reason. With a
// UNIQUE constraint on the merged property the reservation is atomic and the
// duplicates collapse to one
// (cypher.TestConcurrentMerge_AUniqueConstraintCollapsesTheDuplicates).

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ─────────────────────────────────────────────────────────────────────────────
// Merge
// ─────────────────────────────────────────────────────────────────────────────

// MergeSearchFn is a function that executes the search sub-plan for the MERGE
// pattern and returns the matching rows. An empty slice means no match.
type MergeSearchFn func(ctx context.Context) ([]Row, error)

// Merge implements MERGE semantics: match-or-create a pattern.
//
// Merge is NOT safe for concurrent use.
type Merge struct {
	child       Operator
	mutator     GraphMutator
	ctx         context.Context //nolint:containedctx // stored for per-Next ctx check
	searchFn    MergeSearchFn
	schema      map[string]int
	reg         *ConstraintRegistry // nil means no enforcement
	mgr         *index.Manager      // nil when reg is nil
	propsEvalFn PropsEvalFn         // nil when all props are literals
	// labelSrc narrows the row-aware merge search to a label posting list
	// instead of every interned node (#2217). nil falls back to the full walk.
	// It is consulted only by the propsEvalFn path; the literal-props path
	// carries its own source inside searchFn.
	labelSrc MergeLabelSource
	// probe is the row-aware search's optional property-index access path
	// (rmp #2812); nil walks. Like labelSrc it serves only the propsEvalFn path.
	probe *mergeProbeSlot
	// onCreateEvals / onMatchEvals map an action's target (via
	// [MergeActionEvalKey]) to a per-row RHS evaluator for a non-literal
	// ON CREATE / ON MATCH SET expression (e.g. `SET n.num = n.num + 1`).
	// nil when every action's RHS is a literal. See [Merge.applyAction].
	onCreateEvals map[string]ValueEvalFn
	onMatchEvals  map[string]ValueEvalFn

	nodeVar  string
	propsMap ast.Expression // parsed property map (*ast.MapLiteral), nil when absent

	labels          []string
	props           []propLiteral
	onCreateActions []mergeAction
	onMatchActions  []mergeAction
	// onCreateSetAll / onMatchSetAll carry whole-entity ON CREATE / ON MATCH
	// SET actions (`SET n = <expr>` / `SET n += <expr>`) evaluated per row.
	// The per-property [parseMergeActions] path drops such keyless actions, so
	// they are applied separately via [applyWholeEntityValueToNode] (#2031).
	onCreateSetAll []MergeSetAllAction
	onMatchSetAll  []MergeSetAllAction
	checkTarget    MergeTargetCheck
	// outerRelCols carries the endpoint/handle triplet an [Expand] leaves in the
	// row for each relationship variable a PRECEDING clause bound. An action
	// naming one is a legitimate target — `MATCH ()-[rr:U]->() MERGE (z:P)
	// ON CREATE SET rr.w = 7` — but schema-plus-[resolveNodeIDFromRow] only ever
	// understood node values, so such a target was skipped and its write lost
	// silently (rmp #2511). nil when the builder threads none in.
	outerRelCols map[string]RelCols
	// iteration state, reset on each Init call
	matched    []Row
	createdRow Row

	matchedIdx int

	created   bool
	done      bool
	firedOnce bool // tracks whether at least one merge cycle has run
	// leadingClause records that this MERGE is the LEADING clause of its query —
	// it has no driving clause at all, so its child is the synthetic single-row
	// leaf rather than a real subplan. It is decided by plan shape in the physical
	// builder (see [Merge.WithLeadingClause]) and NEVER inferred at runtime from
	// whether rows arrived, because an exhausted child looks identical in both
	// cases and guessing created data no statement asked for (rmp #2512).
	leadingClause bool

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// mergeAction is a pre-parsed ON CREATE / ON MATCH SET item. Two shapes
// are supported:
//
//   - Property assignment (`n.name = "Alice"`): nodeVar, key, value populated,
//     setLabels nil.
//   - Label set (`SET a:Foo:Bar`): nodeVar populated, setLabels carries the
//     list of label names to add to the node. key and value are empty in
//     this case.
type mergeAction struct {
	nodeVar   string
	key       string
	value     string // opaque literal string; empty for label-set actions
	setLabels []string
	// ord is the item's position in its ON CREATE / ON MATCH list. It keys the
	// item's evaluator ([MergeActionEvalKey]) and orders the item against the
	// whole-entity items ([applyMergeItemsInOrder]) (rmp #2953).
	ord int
}

// MergeItem is one ON CREATE / ON MATCH SET item in structured form: a property
// item sets Key and Value, a label item sets Labels. The names are the query's
// identifiers verbatim, whatever characters they hold (rmp #3780).
type MergeItem struct {
	// TargetVar is the variable the item writes.
	TargetVar string
	// Key is the property key, and Value the printed right-hand side: parsed when
	// it is a literal, otherwise computed by the evaluator registered under
	// [MergeActionEvalKey].
	Key, Value string
	// Labels are the labels to add.
	Labels []string
	// Ord is the item's position in its list.
	Ord int
}

// mergeActionsOf converts items to the operators' internal form.
func mergeActionsOf(items []MergeItem) []mergeAction {
	if len(items) == 0 {
		return nil
	}
	out := make([]mergeAction, len(items))
	for i := range items {
		it := &items[i]
		out[i] = mergeAction{nodeVar: it.TargetVar, key: it.Key, value: it.Value, setLabels: it.Labels, ord: it.Ord}
	}
	return out
}

// WithActionItems attaches the ON CREATE / ON MATCH property and label items in
// structured form, replacing any that [NewMerge] parsed from text. Returns op for
// chaining.
func (op *Merge) WithActionItems(onCreate, onMatch []MergeItem) *Merge {
	op.onCreateActions = mergeActionsOf(onCreate)
	op.onMatchActions = mergeActionsOf(onMatch)
	return op
}

// NewMerge creates a Merge operator.
//
// nodeVar is the variable bound to the merged node. labels and properties are
// the node-pattern components used when creating a new node; properties is the
// parsed property map (a *ast.MapLiteral, nil when absent), whose keys are used
// verbatim. onCreateStrs and
// onMatchStrs are SET items as text (see [parseMergeActions] for its limits; the
// engine passes none and uses [Merge.WithActionItems]). searchFn
// executes the read side of the match. schema maps variable names to column
// indices. mutator is the graph write surface.
func NewMerge(
	nodeVar string,
	labels []string,
	properties ast.Expression,
	onCreateStrs, onMatchStrs []string,
	searchFn MergeSearchFn,
	schema map[string]int,
	child Operator,
	mutator GraphMutator,
) (*Merge, error) {
	lb := make([]string, len(labels))
	copy(lb, labels)

	props, err := propMapDeferred(properties)
	if err != nil {
		return nil, fmt.Errorf("exec: Merge: parse properties %q: %w", propMapText(properties), err)
	}

	onCreate, err := parseMergeActions(onCreateStrs)
	if err != nil {
		return nil, fmt.Errorf("exec: Merge: parse ON CREATE actions: %w", err)
	}
	onMatch, err := parseMergeActions(onMatchStrs)
	if err != nil {
		return nil, fmt.Errorf("exec: Merge: parse ON MATCH actions: %w", err)
	}

	return &Merge{
		nodeVar:         nodeVar,
		labels:          lb,
		propsMap:        properties,
		props:           props,
		onCreateActions: onCreate,
		onMatchActions:  onMatch,
		searchFn:        searchFn,
		schema:          schema,
		child:           child,
		mutator:         mutator,
	}, nil
}

// WithParams re-resolves the property map with the supplied query parameters
// for $name substitution. Returns op for chaining.
func (op *Merge) WithParams(params map[string]expr.Value) (*Merge, error) {
	if len(params) == 0 {
		return op, nil
	}
	props, err := propMapWithParams(op.propsMap, params, true)
	if err != nil {
		return nil, fmt.Errorf("exec: Merge: parse properties %q: %w", propMapText(op.propsMap), err)
	}
	op.props = props
	return op, nil
}

// WithConstraints attaches a ConstraintRegistry and index.Manager for
// pre-write enforcement in ON CREATE and ON MATCH actions. Both must be
// non-nil. Returns op for chaining.
func (op *Merge) WithConstraints(reg *ConstraintRegistry, mgr *index.Manager) *Merge {
	op.reg = reg
	op.mgr = mgr
	return op
}

// WithActionEvals attaches per-row RHS evaluators for ON CREATE / ON MATCH
// property-set items whose right-hand side is a non-literal expression
// (keyed by [MergeActionEvalKey]). Without these, a self-referential
// assignment such as `ON MATCH SET n.num = n.num + 1` fails to parse as a
// literal and is silently dropped (#1965). Returns op for chaining.
func (op *Merge) WithActionEvals(onCreate, onMatch map[string]ValueEvalFn) *Merge {
	op.onCreateEvals = onCreate
	op.onMatchEvals = onMatch
	return op
}

// WithTargetCheck attaches the check of the action targets a preceding clause
// computed; see [MergeTargetCheck]. Returns op for chaining.
func (op *Merge) WithTargetCheck(check MergeTargetCheck) *Merge {
	op.checkTarget = check
	return op
}

// WithSetAllActions attaches whole-entity ON CREATE / ON MATCH SET actions
// (`SET n = <expr>` / `SET n += <expr>`), which the per-property action path
// cannot represent. Each is evaluated per row and applied via
// [applyWholeEntityValueToNode] (#2031). Returns op for chaining.
func (op *Merge) WithSetAllActions(onCreate, onMatch []MergeSetAllAction) *Merge {
	op.onCreateSetAll = onCreate
	op.onMatchSetAll = onMatch
	return op
}

// WithOuterRelCols attaches, per relationship variable bound by a preceding
// clause, the (src, edge, dst) column triplet the [Expand] operator writes into
// the row, so an action targeting one can be resolved (rmp #2511). May be nil.
// Returns op for chaining.
func (op *Merge) WithOuterRelCols(cols map[string]RelCols) *Merge {
	op.outerRelCols = cols
	return op
}

// WithLeadingClause declares whether this MERGE is the LEADING clause of its
// query — that is, whether it has a driving clause at all. Pass true only when
// the plan has no preceding clause feeding the MERGE; the physical builder
// decides this from the logical plan (a nil IR child), never the operator from
// its runtime behaviour. Returns op for chaining.
//
// openCypher executes an updating clause once per incoming row: CIP2015-10-27
// "State visibility between clauses" tabulates nodes-created against rows-in for
// `MATCH () CREATE ()`, and gives the leading clause exactly one incoming row.
// A leading MERGE therefore runs once against the empty row, and a MERGE whose
// driving clause produced no rows runs not at all.
//
// Both cases reach [Merge.Next] as an exhausted child, which is why the
// distinction cannot be recovered there: the operator used to fire whenever no
// row had ever arrived, so `MATCH (m:M {name:'absent'}) MERGE (q:Q)` created a
// :Q node on a statement that matched nothing (rmp #2512).
func (op *Merge) WithLeadingClause(leading bool) *Merge {
	op.leadingClause = leading
	return op
}

// isOuterRelVar reports whether targetVar names a relationship bound by a
// PRECEDING clause — one of the variables [Merge.WithOuterRelCols] threads in.
//
// The node arms must ask this BEFORE they try to read the variable's column as a
// node id. Since rmp #2317 a relationship rides in the row as a bare
// [expr.IntegerValue] holding the instance's stable HANDLE, which is a different
// namespace from [graph.NodeID] and shares its representation:
// [resolveNodeIDFromRow] converts one to the other unconditionally, so a handle
// that happens to equal an existing node's id resolved to that unrelated node and
// the action wrote its property THERE — a silent misdirected write, not merely a
// lost one (rmp #2515). Node ids are not dense, so whether any node carries the
// value of a given handle varies with the graph; the defect therefore surfaced
// only intermittently while being fully deterministic for a given graph.
//
// [resolveRowEntity] disambiguates the same integer with the same evidence; this
// predicate simply stops the node arms from answering first and answering wrong.
func (op *Merge) isOuterRelVar(targetVar string) bool {
	_, ok := op.outerRelCols[targetVar]
	return ok
}

// resolveActionRel resolves an action target that is not a node in scope but may
// be a relationship bound by a preceding clause. Reports ok=false for anything
// else, which the callers skip exactly as they always skipped an unresolvable
// target.
func (op *Merge) resolveActionRel(targetVar string, row Row) (entityBinding, bool) {
	if op.schema == nil {
		return entityBinding{}, false
	}
	ent, ok := resolveRowEntity(targetVar, op.schema, op.outerRelCols, row, op.mutator)
	if !ok || !ent.isRel {
		return entityBinding{}, false
	}
	return ent, true
}

// applyItems applies one ON CREATE / ON MATCH list to row in source order —
// the per-property and label items and the whole-entity items interleaved by
// position ([applyMergeItemsInOrder]) — so each item sees every earlier item's
// write (rmp #2953). After each item the target's value in row is refreshed
// ([refreshRowEntityValue]), so a later item that reads it through a projected
// node or relationship value sees the write too.
func (op *Merge) applyItems(actions []mergeAction, evals map[string]ValueEvalFn, setAll []MergeSetAllAction, row Row) error {
	return applyMergeItemsInOrder(actions, setAll,
		func(a *mergeAction) error {
			if err := op.checkTarget.check(a.nodeVar, row); err != nil {
				return err
			}
			if err := op.applyAction(a, evals, row); err != nil {
				return err
			}
			refreshRowEntityValue(op.mutator, op.schema, a.nodeVar, row)
			return nil
		},
		func(a MergeSetAllAction) error {
			if err := op.checkTarget.check(a.TargetVar, row); err != nil {
				return err
			}
			if err := op.applySetAllAction(a, row); err != nil {
				return err
			}
			refreshRowEntityValue(op.mutator, op.schema, a.TargetVar, row)
			return nil
		},
	)
}

// applySetAllAction applies one whole-entity SET action to the node it names,
// resolved from row exactly as [Merge.applyAction] resolves a property action,
// falling back to a relationship bound by a preceding clause (rmp #2511).
func (op *Merge) applySetAllAction(a MergeSetAllAction, row Row) error {
	nodeKey, ok := op.resolveActionNodeKey(a.TargetVar, row)
	if !ok {
		ent, isRel := op.resolveActionRel(a.TargetVar, row)
		if !isRel {
			return nil
		}
		v, err := a.Eval(row)
		if err != nil {
			return err
		}
		if err := applyWholeEntityValueToEdge(
			op.mutator, a.TargetVar, ent.relSrcKey, ent.relDstKey, ent.relHandle, a.IsReplace, v,
		); err != nil {
			return err
		}
		return nil
	}
	v, err := a.Eval(row)
	if err != nil {
		return err
	}
	if err := applyWholeEntityValueToNode(op.mutator, a.TargetVar, nodeKey, a.IsReplace, v); err != nil {
		return err
	}
	return nil
}

// resolveActionNodeKey resolves the node key an ON CREATE / ON MATCH action
// targets: via the schema column first, then falling back to column 0 when the
// action names the merge variable and that column carries the node id.
//
// A relationship bound by a preceding clause is declined outright — see
// [Merge.isOuterRelVar] for why its column must never reach a node-id lookup.
func (op *Merge) resolveActionNodeKey(targetVar string, row Row) (string, bool) {
	if op.isOuterRelVar(targetVar) {
		return "", false
	}
	if id, err := resolveNodeIDFromRow(targetVar, op.schema, row); err == nil {
		if nodeKey, ok := op.mutator.ResolveNodeLabel(id); ok {
			return nodeKey, true
		}
	}
	if targetVar == op.nodeVar && len(row) > 0 {
		if iv, ok := row[0].(expr.IntegerValue); ok {
			if nodeKey, ok := op.mutator.ResolveNodeLabel(graph.NodeID(iv)); ok {
				return nodeKey, true
			}
		}
	}
	return "", false
}

// WithPropsEvalFn attaches a per-row property evaluator. When fn is non-nil
// the operator re-evaluates the MERGE node-pattern property map against each
// driving row and uses the merged (literal ∪ dynamic) property set both as
// the search predicate and as the ON CREATE node-property writes. Required
// for MERGE patterns whose inline property map contains variable references
// such as `MERGE (p:Person {login: prop.login})` after an UNWIND.
//
// Returns op for chaining.
func (op *Merge) WithPropsEvalFn(fn PropsEvalFn) *Merge {
	op.propsEvalFn = fn
	return op
}

// WithLabelSource attaches the label posting-list source that narrows the
// row-aware merge search to the nodes carrying a pattern label, instead of
// every interned node (#2217). It is the access path that makes the
// UNWIND-MERGE bulk-ingest idiom scale with the label's population rather than
// with the size of the whole graph.
//
// src may be nil, in which case the search keeps the full walk. Returns op for
// chaining.
func (op *Merge) WithLabelSource(src MergeLabelSource) *Merge {
	op.labelSrc = src
	return op
}

// WithIndexProber attaches the property-index access path of the row-aware
// merge search (rmp #2812): when an index covers one of the pattern's
// (label, property) pairs and the probe can prove its answer complete, the
// candidates come from the index instead of the label posting list, and are
// re-checked in full exactly as the walk's are. It is what makes the
// UNWIND-MERGE bulk-ingest idiom cost one index lookup per row rather than one
// label walk.
//
// prober may be nil, which keeps the walk. Returns op for chaining.
func (op *Merge) WithIndexProber(prober MergeIndexProber) *Merge {
	op.probe = newMergeProbeSlot(prober)
	return op
}

// Init initialises the operator: executes the search plan, then dispatches
// to the ON MATCH or ON CREATE branch depending on whether the search
// returned any rows.
//
// It also seeds the target graph's key sequence once per graph
// ([seedNodeKeySequence]); uniqueness against __cx_merge_<hex> keys the graph
// already holds rests on [mintNodeKey]'s probe (rmp #3015).
func (op *Merge) Init(ctx context.Context) error {
	op.resetRunState(ctx)
	seedNodeKeySequence(op.mutator)
	return op.child.Init(ctx)
}

// runMergeForChild executes one search-or-create cycle of the merge pattern
// against the current graph state and buffers the resulting rows so that
// Next can emit them. Called once per upstream child row so a query like
//
//	MATCH (person:Person) MERGE (city:City) RETURN person, city
//
// observes the merged binding once per driving row (the second person row
// re-finds the city created on the first row, rather than skipping the
// merge entirely).
//
// When propsEvalFn is set the property map is re-evaluated against childRow
// and the merged (literal ∪ dynamic) property set drives both the search
// predicate and the ON CREATE writes — the path that powers row-driven
// MERGE shapes such as `MERGE (p:Person {login: prop.login})`.
func (op *Merge) runMergeForChild(childRow Row) error {
	op.matched = op.matched[:0]
	op.matchedIdx = 0
	op.created = false
	op.createdRow = nil

	propsForRow := op.props
	if op.propsEvalFn != nil {
		var mErr error
		propsForRow, mErr = mergeProps(op.props, op.propsEvalFn, childRow)
		if mErr != nil {
			return mErr
		}
	}

	var rows []Row
	var err error
	if op.propsEvalFn != nil {
		rows, err = searchMergeNodes(op.ctx, op.mutator, op.labelSrc, op.probe, op.labels, propsForRow)
	} else {
		rows, err = op.searchFn(op.ctx)
	}
	if err != nil {
		return fmt.Errorf("exec: Merge: search: %w", err)
	}

	if len(rows) > 0 {
		// Combine each matching node with the driving child row so the
		// downstream projection sees both bindings.
		combined := make([]Row, 0, len(rows))
		for _, mr := range rows {
			combined = append(combined, op.combineRows(childRow, mr))
		}
		return op.runOnMatchPath(combined)
	}
	return op.runOnCreatePathWithProps(childRow, propsForRow)
}

// combineRows appends mergeRow's columns to childRow, growing the schema-
// mapped node slot of the merge variable when the child row does not
// already include it.
func (op *Merge) combineRows(childRow, mergeRow Row) Row {
	if len(mergeRow) == 0 {
		return childRow
	}
	mergeCol, ok := op.schema[op.nodeVar]
	if !ok || mergeCol < len(childRow) {
		// No dedicated merge column or it overlaps an existing slot —
		// fall back to a verbatim child-row passthrough; the downstream
		// projection will resolve the merge variable via the schema
		// lookup against whatever column carries the merge node.
		out := make(Row, len(childRow), len(childRow)+len(mergeRow))
		copy(out, childRow)
		return append(out, mergeRow...)
	}
	out := make(Row, mergeCol+1)
	copy(out, childRow)
	out[mergeCol] = mergeRow[0]
	return out
}

// resetRunState clears the per-Init state so the operator can be re-Init'd
// without leaking buffered matches from a previous invocation.
func (op *Merge) resetRunState(ctx context.Context) {
	op.ctx = ctx
	op.matched = op.matched[:0]
	op.matchedIdx = 0
	op.created = false
	op.createdRow = nil
	op.done = false
	op.firedOnce = false
}

// runOnMatchPath applies each ON MATCH action to every row returned by the
// search sub-plan and buffers the rows for emission from Next.
func (op *Merge) runOnMatchPath(rows []Row) error {
	for i := range rows {
		if applyErr := op.applyItems(op.onMatchActions, op.onMatchEvals, op.onMatchSetAll, rows[i]); applyErr != nil {
			return fmt.Errorf("exec: Merge: ON MATCH: %w", applyErr)
		}
	}
	op.matched = rows
	return nil
}

// runOnCreatePathWithProps enforces declared constraints, creates the merge
// node, attaches its labels and properties, runs ON CREATE actions, and primes
// the operator to emit the freshly created row. It accepts the resolved
// property set so that row-aware MERGE (`MERGE (p:Person {login: prop.login})`)
// writes the per-row values rather than the static literal-only set.
//
// The created node is combined with childRow BEFORE the ON CREATE actions run
// so their per-row RHS evaluators see a schema-consistent row — the merge
// variable at its schema column and every driving-clause binding at its own —
// exactly as the ON MATCH path already does. Without this an expression
// action such as `ON CREATE SET n.x = other.y` could not resolve `other`.
func (op *Merge) runOnCreatePathWithProps(childRow Row, props []propLiteral) error {
	// Reserved inside SetNodeProperty (rmp #2358); the labels are attached before
	// any property is written, below, so the reservation sees the full label set.
	nodeKey := op.freshNodeKey()
	nodeID, err := op.mutator.AddNode(nodeKey)
	if err != nil {
		return fmt.Errorf("exec: Merge: ON CREATE AddNode: %w", err)
	}
	for _, lbl := range op.labels {
		if serr := op.mutator.SetNodeLabel(nodeKey, lbl); serr != nil {
			return fmt.Errorf("exec: Merge: ON CREATE SetNodeLabel: %w", serr)
		}
	}
	for _, p := range props {
		if serr := op.mutator.SetNodeProperty(nodeKey, p.key, p.value); serr != nil {
			// A refusal of the pattern's own key by a holder this snapshot cannot
			// see is the concurrent-MERGE creation race, not a violation (rmp #2987).
			serr = classifyMergeUniqueViolation(op.ctx, op.mutator, op.labelSrc, op.probe, op.labels, p, serr)
			return fmt.Errorf("exec: Merge: ON CREATE SetNodeProperty: %w", serr)
		}
	}

	createdRow := op.combineRows(childRow, Row{expr.IntegerValue(int64(nodeID))})
	if applyErr := op.applyItems(op.onCreateActions, op.onCreateEvals, op.onCreateSetAll, createdRow); applyErr != nil {
		return fmt.Errorf("exec: Merge: ON CREATE: %w", applyErr)
	}
	op.created = true
	op.createdRow = createdRow
	return nil
}

// Next emits one row: either a matched row (ON MATCH) or the created row
// (ON CREATE), each emitted exactly once.
func (op *Merge) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	for {
		// Emit any rows buffered from the previous child row.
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
		// Drained — pull the next child row, run the merge cycle.
		childRow, ok, err := nextRow(op.child, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			// Child has no more rows. openCypher runs MERGE once per incoming
			// row, so a driving clause that produced none produces no execution
			// at all (rmp #2512) — this arm must NOT create the pattern.
			//
			// The sole exception is the LEADING-clause plan shape, which has no
			// driving clause: it owns the query's one initial empty row and so
			// fires once against it. That is decided by the plan builder, not
			// discovered here. In the physical plan the shape is already driven
			// by [SingleRow], which delivers that row through the branch below,
			// so this is the belt to its braces — and the contract an operator
			// built directly against an empty child relies on.
			if op.leadingClause && !op.firedOnce {
				op.firedOnce = true
				op.done = true
				if err := op.runMergeForChild(Row{}); err != nil {
					return false, err
				}
				continue
			}
			op.done = true
			return false, nil
		}
		op.firedOnce = true
		if err := op.runMergeForChild(childRow); err != nil {
			return false, err
		}
	}
}

// Close closes the child operator.
func (op *Merge) Close() error {
	return op.child.Close()
}

// freshNodeKey returns a "__cx_merge_<hex>" key that op.mutator's graph does
// not hold (see [mintNodeKey]). The key is never visible to Cypher callers;
// only the NodeID is emitted into the row. The form (synthKeyPrefix +
// mergeKeyInfix + hex) is parsed by [parseSynthKeySuffix] so [Merge.Init] /
// [CreateNode.Init] seed the shared counter past it on recovery.
func (op *Merge) freshNodeKey() string {
	return mintNodeKey(op.mutator, mergeKeyInfix)
}

// applyAction applies one mergeAction to a row. The row is expected to
// carry an IntegerValue NodeID at column 0 when op.nodeVar is involved.
//
// evals maps an action's target (via [MergeActionEvalKey]) to a per-row
// evaluator for a non-literal RHS expression; it is the ON CREATE or ON MATCH
// evaluator set depending on which branch is running. When a property-set
// action's RHS is not a literal, the evaluator computes its value against row
// so `ON MATCH SET n.num = n.num + 1` reads the node's current value instead
// of being silently dropped (#1965).
func (op *Merge) applyAction(a *mergeAction, evals map[string]ValueEvalFn, row Row) error {
	var nodeKey string
	var nodeID graph.NodeID
	var resolved bool

	// Try to resolve via schema first — unless the target is a relationship
	// bound by a preceding clause, whose column carries a handle rather than a
	// node id and must not be read as one ([Merge.isOuterRelVar], rmp #2515).
	if !op.isOuterRelVar(a.nodeVar) {
		id, schemaErr := resolveNodeIDFromRow(a.nodeVar, op.schema, row)
		if schemaErr == nil {
			if nodeKey, resolved = op.mutator.ResolveNodeLabel(id); resolved {
				nodeID = id
			}
		}
	}

	// Fall back: if the action targets op.nodeVar and the created row has
	// a NodeID at column 0.
	if !resolved && a.nodeVar == op.nodeVar && len(row) > 0 {
		if iv, ok := row[0].(expr.IntegerValue); ok {
			if nodeKey, resolved = op.mutator.ResolveNodeLabel(graph.NodeID(iv)); resolved {
				nodeID = graph.NodeID(iv)
			}
		}
	}

	if !resolved {
		// Not a node in scope. A relationship bound by a preceding clause is
		// still a legitimate target; resolveNodeIDFromRow only understands node
		// values, so such an action used to be skipped and lost (rmp #2511).
		if ent, isRel := op.resolveActionRel(a.nodeVar, row); isRel {
			if err := op.applyRelAction(ent, a, evals, row); err != nil {
				return err
			}
		}
		return nil
	}

	// Label-set action (`SET a:Foo:Bar`): add every label to the node.
	if len(a.setLabels) > 0 {
		// Attaching a label puts the node under every UNIQUE constraint declared
		// on that label. SetNodeLabel reserves for it, at the mutator choke point
		// (rmp #2358) — this was one of the three label-write sites that had to be
		// found and fixed one by one when enforcement lived in the operators
		// (rmp #2352), which is the reason it no longer lives here.
		for _, lbl := range a.setLabels {
			if serr := op.mutator.SetNodeLabel(nodeKey, lbl); serr != nil {
				if isConstraintViolation(serr) {
					return serr
				}
				return fmt.Errorf("exec: Merge: action SetNodeLabel %q: %w", lbl, serr)
			}
		}
		return nil
	}

	// Property-set action. Resolve the value: literal fast path first,
	// then the per-row expression evaluator for a non-literal RHS. The
	// evaluator sees the row with the target's NodeID pinned at its schema
	// column, so `a.nodeVar.<key>` reads the matched/created node.
	pv, ok, remove, err := op.resolveActionValue(a, evals, op.actionEvalRow(row, a.nodeVar, nodeID))
	if err != nil {
		return err
	}
	if remove {
		// The RHS evaluated to null → openCypher removes the property.
		// DelNodeProperty releases (rmp #2358).
		if err := op.mutator.DelNodeProperty(nodeKey, a.key); err != nil {
			return err
		}
		return nil
	}
	if !ok {
		// A non-literal RHS with no evaluator, or an evaluator no-op (eval
		// error / unstorable type — matching regular SET). No write.
		return nil
	}
	// Released-then-reserved inside SetNodeProperty (rmp #2358), which is what
	// stops the replaced value leaking as a permanent phantom reservation
	// (#1904) and an idempotent MERGE self-set being rejected as its own
	// duplicate.
	if serr := op.mutator.SetNodeProperty(nodeKey, a.key, pv); serr != nil {
		if isConstraintViolation(serr) {
			return serr
		}
		return fmt.Errorf("exec: Merge: action SetNodeProperty: %w", serr)
	}
	return nil
}

// resolveActionValue resolves the value for a MERGE property-set action.
//
// It returns (value, ok, remove, err):
//   - a literal RHS returns (pv, true, false, nil) — the fast path;
//   - a literal null RHS returns (_, false, true, nil), a removal request, as SET
//     does (rmp #3908);
//   - a non-literal RHS with a registered evaluator returns the evaluated
//     value (pv, true, false, nil), a removal request (_, false, true, nil)
//     when it evaluates to null, or a no-op (_, false, false, nil) when the
//     evaluator reports no value (eval error / unstorable type — matching how
//     regular SET degrades), or a hard error for an unstorable-map RHS;
//   - a non-literal RHS with no evaluator returns (_, false, false, nil) — the
//     prior skip behaviour (defensive: every non-literal action is wired with
//     an evaluator by the physical builder).
//
// evalRow is the row the per-row evaluator runs against. The node path passes the
// row with the target pinned at its schema column ([Merge.actionEvalRow]); the
// relationship path passes the row unchanged, since it already carries the bound
// relationship and pinning a NodeID over it would destroy the binding.
func (op *Merge) resolveActionValue(a *mergeAction, evals map[string]ValueEvalFn, evalRow Row) (pv lpg.PropertyValue, ok, remove bool, err error) {
	lit, perr := parsePropValue(a.value)
	switch {
	case perr == nil:
		return lit, true, false, nil
	case isNullPropertyValueErr(perr):
		return lpg.PropertyValue{}, false, true, nil
	case isInvalidPropertyValueErr(perr):
		// A nested collection, or a list with a null element, is a hard
		// InvalidPropertyType error, not a deferrable non-literal RHS:
		// fail-stop rather than drop the action (F3, rmp #2941).
		return lpg.PropertyValue{}, false, false, perr
	default:
		fn, has := evals[MergeActionEvalKey(a.ord, a.nodeVar, a.key)]
		if !has {
			return lpg.PropertyValue{}, false, false, nil
		}
		val, isNull, hasValue, evalErr := fn(evalRow)
		if evalErr != nil {
			return lpg.PropertyValue{}, false, false, evalErr
		}
		if isNull {
			return lpg.PropertyValue{}, false, true, nil
		}
		if !hasValue {
			return lpg.PropertyValue{}, false, false, nil
		}
		return val, true, false, nil
	}
}

// applyRelAction applies one per-property mergeAction to the relationship
// instance ent names — a relationship bound by a clause preceding the MERGE
// (rmp #2511). ent.relHandle is the row's own stable handle, so the write pins
// the bound parallel instance rather than the pair's first edge; 0 means the
// storage carries no stable handle and only the per-pair store exists.
//
// A label-set action cannot occur on a relationship (sema rejects `SET r:Foo`),
// so it is a defensive no-op. Value resolution reuses [Merge.resolveActionValue]
// with the row unchanged, which is where a relationship RHS such as `rr.n + 1`
// reads the bound relationship's current properties.
func (op *Merge) applyRelAction(ent entityBinding, a *mergeAction, evals map[string]ValueEvalFn, row Row) error {
	if len(a.setLabels) > 0 {
		return nil
	}
	pv, ok, remove, err := op.resolveActionValue(a, evals, row)
	if err != nil {
		return err
	}
	if remove {
		if err := delEdgeProp(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle, a.key); err != nil {
			return err
		}
		return nil
	}
	if !ok {
		return nil
	}
	return setEdgeProp(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle, a.key, pv)
}

// actionEvalRow returns a row for a per-row RHS evaluator: a copy of row with
// targetVar's NodeID pinned at its schema column so `targetVar.<key>` resolves
// to the matched/created node's current stored value regardless of how the
// caller laid out the row. Other columns are preserved so cross-variable
// references (`SET n.x = other.y`) still resolve. When targetVar has no schema
// column the row is returned unchanged (best effort).
func (op *Merge) actionEvalRow(row Row, targetVar string, nodeID graph.NodeID) Row {
	col, ok := op.schema[targetVar]
	if !ok {
		return row
	}
	width := len(row)
	if col+1 > width {
		width = col + 1
	}
	out := make(Row, width)
	copy(out, row)
	out[col] = expr.IntegerValue(int64(nodeID))
	return out
}

// MergeActionEvalKey composes the map key under which a MERGE ON CREATE /
// ON MATCH property-set action's per-row RHS evaluator is registered and
// looked up. ord is the item's position in its ON CREATE / ON MATCH list,
// targetVar is the entity variable the action writes (a node, a bound
// endpoint, or a relationship variable) and key is the property key. The
// position is part of the key because two items may write the same property:
// keyed on (variable, property) alone, `ON MATCH SET n.c = n.id + 1,
// n.c = n.c * 10` registered one evaluator for both items, so the first item
// ran the second's right-hand side (rmp #2953). The NUL separator cannot appear
// in a Cypher identifier, so the composed key is unambiguous. The physical
// builder ([cypher] package) and the operators here must agree on this
// encoding, so it is defined once and exported.
func MergeActionEvalKey(ord int, targetVar, key string) string {
	return strconv.Itoa(ord) + "\x00" + targetVar + "\x00" + key
}

// parseMergeActions parses a slice of opaque SET-item strings into structured
// mergeAction values. Two surface shapes are recognised:
//
//   - `var.key = value`            → property assignment
//   - `var:Label1:Label2…`         → label-set on the node
//
// Items that do not match either pattern are silently skipped.
//
// The text does not mark where a name ends, so a variable, key or label holding
// `=`, `.`, `:` or edge whitespace is misread. The engine therefore never
// parses query text here: it passes [MergeItem]s (rmp #3780).
func parseMergeActions(strs []string) ([]mergeAction, error) {
	out := make([]mergeAction, 0, len(strs))
	for ord, s := range strs {
		s = strings.TrimSpace(s)
		if eqIdx := strings.Index(s, "="); eqIdx >= 0 {
			lhs := strings.TrimSpace(s[:eqIdx])
			rhs := strings.TrimSpace(s[eqIdx+1:])
			dotIdx := strings.LastIndex(lhs, ".")
			if dotIdx < 0 {
				continue
			}
			varName := strings.TrimSpace(lhs[:dotIdx])
			key := strings.TrimSpace(lhs[dotIdx+1:])
			out = append(out, mergeAction{nodeVar: varName, key: key, value: rhs, ord: ord})
			continue
		}
		// Label-set form: identifier followed by one or more `:Label` parts.
		if colonIdx := strings.Index(s, ":"); colonIdx > 0 {
			varName := strings.TrimSpace(s[:colonIdx])
			rest := s[colonIdx+1:]
			parts := strings.Split(rest, ":")
			labels := make([]string, 0, len(parts))
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					labels = append(labels, p)
				}
			}
			if varName != "" && len(labels) > 0 {
				out = append(out, mergeAction{nodeVar: varName, setLabels: labels, ord: ord})
			}
		}
	}
	return out, nil
}
