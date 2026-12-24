package exec

// set.go — SetProperty and SetLabels write operators (task-271).
//
// SetProperty updates a single property (or replaces/merges all properties)
// on a node or relationship that is already bound in the current row.
//
// SetLabels adds one or more labels to an already-bound node.
//
// # Property assignment modes
//
// The IR translator encodes three assignment modes via the PropertyKey field:
//   - Non-empty key + value expression: single-property SET n.key = expr
//   - Empty key + value expression: whole-entity replacement  SET n = {…}
//   - Empty key + "+=" prefix in value string: merge  SET n += {…}
//
// For the current IR (opaque string expressions) only literal map values are
// evaluated; variable expressions are treated as Null and produce a no-op.
//
// # Concurrency
//
// SetProperty and SetLabels are NOT safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ─────────────────────────────────────────────────────────────────────────────
// SetProperty
// ─────────────────────────────────────────────────────────────────────────────

// RelCols carries the raw column indices that the Expand operator places for a
// relationship variable. SetProperty and RemoveProperty use it to reconstruct
// the (src, dst) endpoint keys when the bound entity is a relationship rather
// than a node.
//
// SrcCol and DstCol hold the endpoint NodeIDs as IntegerValue. EdgeCol holds
// the bound parallel instance's stable per-edge handle (= schema[entityVar];
// rmp #2317), which [resolveRelHandle] reads so a relationship SET/REMOVE
// maintains the per-instance by-handle property store (#1686). EdgeCol may be 0
// only when it genuinely is column 0; callers distinguish "no handle" by
// resolveRelHandle returning 0, not by the column index.
type RelCols struct {
	SrcCol  int
	DstCol  int
	EdgeCol int
}

// errSetNullTarget is the sentinel resolveEntity returns when the schema
// column for the SET target carries a null value. SET on a null entity is
// a no-op per openCypher 9 §3.5.4; the operator treats this sentinel as
// "skip the mutation but keep the row in the stream".
var errSetNullTarget = errors.New("exec: SET target is NULL — no-op")

// ValueEvalFn evaluates a SET RHS expression against the current input row
// and returns the resulting property value plus a flag distinguishing the
// "no value produced" case from the "explicit null" case. The exec operator
// uses null/no-value semantics to either delete (null) or no-op (no value).
type ValueEvalFn func(row Row) (value lpg.PropertyValue, isNull bool, hasValue bool, err error)

// SetProperty sets or replaces properties on an already-bound node or
// relationship per input row. The entity is identified by entityVar. For
// nodes, the column value must be an IntegerValue-encoded NodeID or a
// NodeValue. For relationships, call WithRelCols to supply the endpoint
// column indices.
//
// SetProperty is NOT safe for concurrent use.
type SetProperty struct {
	child       Operator
	mutator     GraphMutator
	ctx         context.Context //nolint:containedctx // stored for per-Next ctx check
	valueEvalFn ValueEvalFn     // non-nil → evaluate the AST per row
	schema      map[string]int
	relCols     *RelCols              // non-nil when entityVar is a relationship
	params      map[string]expr.Value // query parameters for $name substitution
	reg         *ConstraintRegistry   // nil means no enforcement
	mgr         *index.Manager        // nil when reg is nil
	entityVar   string
	propertyKey string        // empty → whole-entity assignment
	valueExpr   string        // opaque literal string from IR
	parsedMap   []propLiteral // cached parse of valueExpr when it is a literal map
	merge       bool          // true when mode is SET n += {…}
	list        *setList      // the items of a run of SET n.k = …, of which this is the first; nil for one

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewSetProperty creates a SetProperty operator.
//
// entityVar is the variable name of the target node or relationship. propertyKey
// is the property key for single-property mode; pass empty for whole-entity
// mode. valueExpr is the opaque literal string from the IR. schema maps
// variable names to column indices. mutator is the graph write surface.
func NewSetProperty(
	entityVar, propertyKey, valueExpr string,
	schema map[string]int,
	child Operator,
	mutator GraphMutator,
) (*SetProperty, error) {
	merge := false
	rawExpr := valueExpr
	if strings.HasPrefix(rawExpr, "+=") {
		merge = true
		rawExpr = strings.TrimSpace(rawExpr[2:])
	}

	var parsedMap []propLiteral
	if propertyKey == "" {
		// Whole-entity mode: parse the map literal now so construction fails
		// fast on invalid syntax.
		var err error
		parsedMap, err = parsePropLiteral(rawExpr)
		if err != nil {
			return nil, fmt.Errorf("exec: SetProperty: parse map %q: %w", rawExpr, err)
		}
	}

	return &SetProperty{
		entityVar:   entityVar,
		propertyKey: propertyKey,
		valueExpr:   rawExpr,
		merge:       merge,
		schema:      schema,
		child:       child,
		mutator:     mutator,
		parsedMap:   parsedMap,
	}, nil
}

// WithConstraints attaches a ConstraintRegistry and index.Manager for
// pre-write enforcement. Both must be non-nil. Returns op for chaining.
func (op *SetProperty) WithConstraints(reg *ConstraintRegistry, mgr *index.Manager) *SetProperty {
	op.reg = reg
	op.mgr = mgr
	return op
}

// WithValueEvalFn attaches a per-row evaluator for the SET RHS expression.
// The closure is invoked whenever the operator needs to compute the new
// property value; it takes priority over the literal-string parser path
// for single-property assignments.
func (op *SetProperty) WithValueEvalFn(fn ValueEvalFn) *SetProperty {
	op.valueEvalFn = fn
	return op
}

// WithParams attaches query parameters for $name substitution in value
// expressions. Returns op for chaining.
func (op *SetProperty) WithParams(params map[string]expr.Value) *SetProperty {
	op.params = params
	return op
}

// WithRelCols marks entityVar as a relationship variable and records the row
// columns that hold the src and dst NodeIDs. Must be called before the first
// Next invocation. Returns op for chaining.
func (op *SetProperty) WithRelCols(rc RelCols) *SetProperty {
	op.relCols = &rc
	return op
}

// Init initialises the operator and its child.
func (op *SetProperty) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.child.Init(ctx)
}

// Next pulls one row from the child and applies the property mutation.
//
// three assignment modes (single, merge, replace) × optional constraint enforcement
func (op *SetProperty) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}

	childRow, ok, err := nextRow(op.child, &op.pull)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	ent, err := op.resolveEntity(op.entityVar, childRow)
	if err != nil {
		if errors.Is(err, errSetNullTarget) {
			*out = childRow
			return true, nil
		}
		return false, fmt.Errorf("exec: SetProperty %q: %w", op.entityVar, err)
	}

	if op.list != nil {
		if err := op.applyList(&ent, childRow); err != nil {
			return false, err
		}
		*out = childRow
		return true, nil
	}

	if ent.isRel {
		// Relationship target: dispatch to edge property methods.
		if err := op.applyToRelationship(ent, childRow); err != nil {
			return false, err
		}
		op.refreshRelRowProperties(childRow, ent)
		refreshRelCells(childRow, op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle)
	} else {
		// Node target: dispatch to node property methods.
		if err := op.applyToNode(ent.nodeKey, childRow); err != nil {
			return false, err
		}
		refreshNodeCells(childRow, op.mutator, ent.nodeKey)
	}

	*out = childRow
	return true, nil
}

// entityBinding is the resolved identity of a node or relationship column.
//
// Exactly one of nodeKey or (relSrcKey, relDstKey) is valid, determined by
// isRel. This avoids separate resolver calls in Next.
type entityBinding struct {
	nodeKey   string // valid when !isRel
	relSrcKey string // valid when isRel
	relDstKey string // valid when isRel
	// relHandle is the stable per-edge handle of the bound parallel
	// relationship instance, resolved from its forward-CSR edge position
	// (valid when isRel). It is 0 when no handle is resolvable — the edge
	// carries no stable handle (pre-handle storage), the binding came from a
	// post-projection RelationshipValue that carries no edge position, or the
	// position did not resolve — in which case the per-instance by-handle store
	// is left untouched and only the per-pair store is written (#1686).
	relHandle uint64
	isRel     bool
}

// resolveEntity extracts the node or relationship identity from the column at
// varName and translates internal IDs to mutator-facing string keys.
//
// When op.relCols is set the entity is a relationship variable. The schema
// column at varName may hold either:
//   - expr.IntegerValue (edge-position counter emitted directly by Expand)
//     → endpoint NodeIDs are read from relCols.SrcCol / relCols.DstCol.
//   - expr.RelationshipValue (produced by a downstream Projection that
//     already reconstructed the relationship from the raw columns)
//     → StartID / EndID are used directly.
func (op *SetProperty) resolveEntity(varName string, row Row) (entityBinding, error) {
	colIdx, ok := op.schema[varName]
	if !ok {
		return entityBinding{}, fmt.Errorf("variable %q not in schema", varName)
	}
	if colIdx >= len(row) {
		return entityBinding{}, fmt.Errorf("column %d out of range (row len %d)", colIdx, len(row))
	}
	// openCypher 9 §3.5.4: SET on a NULL entity is a no-op (the rows pass
	// through unchanged). Surface this via a sentinel that the caller turns
	// into a row pass-through. The sentinel error preserves the existing
	// resolveEntity API for non-null callers.
	if row[colIdx] == nil || expr.IsNull(row[colIdx]) {
		return entityBinding{}, errSetNullTarget
	}
	switch v := row[colIdx].(type) {
	case expr.IntegerValue:
		// Raw Expand output: either a NodeID (node variable) or an edge-position
		// counter (relationship variable). Distinguish by relCols.
		if op.relCols != nil {
			return resolveRelBinding(op.relCols, row, op.mutator)
		}
		nodeKey, resolved := op.mutator.ResolveNodeLabel(graph.NodeID(v))
		if !resolved {
			return entityBinding{}, fmt.Errorf("cannot resolve NodeID %d", graph.NodeID(v))
		}
		return entityBinding{nodeKey: nodeKey}, nil
	case expr.NodeValue:
		nodeKey, resolved := op.mutator.ResolveNodeLabel(graph.NodeID(v.ID))
		if !resolved {
			return entityBinding{}, fmt.Errorf("cannot resolve NodeID %d", graph.NodeID(v.ID))
		}
		return entityBinding{nodeKey: nodeKey}, nil
	case expr.RelationshipValue:
		// Post-projection row: RelationshipValue already has StartID / EndID, and
		// since rmp #2317 its ID is the stable HANDLE — so the write targets the
		// same instance a read resolves. Leaving the handle at 0 here is what made
		// a relationship's properties split-brain across two stores (rmp #2334).
		// The endpoints are normalised to the stored order (rmp #2945).
		ent, ok := relValueEntity(op.mutator, v)
		if !ok {
			return entityBinding{}, fmt.Errorf("cannot resolve relationship endpoints (%d, %d)", v.StartID, v.EndID)
		}
		return ent, nil
	default:
		return entityBinding{}, fmt.Errorf("variable %q is not IntegerValue/NodeValue/RelationshipValue (got %T)", varName, row[colIdx])
	}
}

// resolveRelBinding resolves a relationship entity from the (SrcCol, DstCol)
// pair of row columns that hold endpoint NodeIDs as IntegerValue. It also
// reads the bound parallel instance's stable handle from rc.EdgeCol (when that
// column holds an IntegerValue), so a
// relationship SET/REMOVE can maintain the per-instance by-handle property
// store (#1686). A handle of 0 (no stable identity / unresolved) leaves the
// by-handle store untouched downstream.
//
// The endpoint columns carry the row's TRAVERSAL order, which is not the edge's
// STORAGE order on the reverse hop of an undirected pattern, so the pair is
// normalised by [relStorageDirection] before it becomes a write target (rmp
// #2817).
func resolveRelBinding(rc *RelCols, row Row, mut GraphMutator) (entityBinding, error) {
	srcCol, dstCol := rc.SrcCol, rc.DstCol
	if srcCol >= len(row) || dstCol >= len(row) {
		return entityBinding{}, fmt.Errorf("relationship endpoint columns (%d, %d) out of range (row len %d)", srcCol, dstCol, len(row))
	}
	// A clause below may have put the node itself there, as DELETE does (rmp #3938).
	srcID, srcOK := nodeIDFromValue(row[srcCol])
	dstID, dstOK := nodeIDFromValue(row[dstCol])
	if !srcOK || !dstOK {
		return entityBinding{}, fmt.Errorf("relationship endpoint columns hold no node (%T, %T)", row[srcCol], row[dstCol])
	}
	srcKey, srcResolved := mut.ResolveNodeLabel(srcID)
	dstKey, dstResolved := mut.ResolveNodeLabel(dstID)
	if !srcResolved || !dstResolved {
		return entityBinding{}, fmt.Errorf("cannot resolve relationship endpoint NodeIDs (%d, %d)", srcID, dstID)
	}
	handle := resolveRelHandle(rc, row, srcKey, dstKey, mut)
	stKey, enKey := relStorageDirection(mut, srcKey, dstKey, handle)
	return entityBinding{
		isRel:     true,
		relSrcKey: stKey,
		relDstKey: enKey,
		relHandle: handle,
	}, nil
}

// relStorageDirection maps the row's TRAVERSAL endpoint order onto the edge's
// STORAGE order, returning the (start, end) pair every edge-property mutator on
// the SET path must be keyed by (rmp #2817).
//
// Expand emits (src, r, dst) in the order the pattern was walked. For a directed
// pattern that is always the storage order, but `MATCH (a)-[r:R]-(b)` also walks
// each edge against storage: the reverse hop yields a row whose src/dst columns
// are the SWAP of how the edge is stored. Writing (src, dst) verbatim then
// targets a DIFFERENT edge than the one bound — and when a reciprocal edge
// happens to exist there, the write lands on it. With `(a)-[:R]->(b)` and
// `(b)-[:R]->(a)` both present, `MATCH (n)-[r:R]-(m {key:'b'}) SET r.stamp = …`
// bound both edges and counted two property writes, yet both writes were keyed
// (a, b): one edge was stamped twice and the other never. The read path has
// always normalised this (see relStoredInverted in package cypher, and
// removeEdgeEitherDirection for DELETE); SET did not.
//
// The handle is the exact disambiguator and is consulted first: whichever
// orientation holds a slot carrying it IS the storage orientation — which is
// decisive even for a reciprocal pair, where topology alone cannot tell the two
// edges apart. The slot is asked before the by-handle type record because a
// relationship created through the Go API has no record: keyed by the record
// alone, a reciprocal Go-API pair kept the traversal order and the write landed
// on the other pair's per-pair store (rmp #3356). A Cypher-created edge also
// has its (mandatory, immutable) type recorded by-handle on the pair that
// stores it, which is still consulted after the slot. Without a usable handle
// the decision falls back to topology, matching removeEdgeEitherDirection: swap
// only when the traversal pair holds no edge and the reverse pair does. A pair
// that is ambiguous under both tests keeps the traversal order, so no existing
// single-direction behaviour moves.
func relStorageDirection(mut GraphMutator, srcKey, dstKey string, handle uint64) (string, string) {
	if srcKey == dstKey {
		return srcKey, dstKey // self-loop: both orientations are the same pair
	}
	if handle != 0 {
		if mut.HasEdgeHandle(srcKey, dstKey, handle) {
			return srcKey, dstKey
		}
		if mut.HasEdgeHandle(dstKey, srcKey, handle) {
			return dstKey, srcKey
		}
		if len(mut.EdgeLabelsByHandle(srcKey, dstKey, handle)) > 0 {
			return srcKey, dstKey
		}
		if len(mut.EdgeLabelsByHandle(dstKey, srcKey, handle)) > 0 {
			return dstKey, srcKey
		}
	}
	if !mut.HasEdge(srcKey, dstKey) && mut.HasEdge(dstKey, srcKey) {
		return dstKey, srcKey
	}
	return srcKey, dstKey
}

// resolveRelHandle reads the stable handle of the bound relationship instance
// from rc.EdgeCol. It returns 0 (the no-handle sentinel) when the column is out of
// range or holds neither the handle nor the relationship. A 0 result means "mutate the per-pair
// store only" — never the wrong parallel instance.
//
// # It is now a read, not a resolution (rmp #2317)
//
// The column used to hold a forward-CSR POSITION, which had to be resolved against
// a per-query CSR snapshot to recover the handle (a GraphMutator resolver since
// removed). It holds the handle itself.
//
// That lookup is also what made a relationship's properties SPLIT-BRAIN across two
// stores (rmp #2334): a post-projection row carries a self-describing
// RelationshipValue and no position, so the lookup returned 0 and the write went to
// the per-pair store, while a read off the raw triplet resolved by handle and never
// looked there. The same edge then reported two different values depending on query
// shape. With the handle carried in the value, both paths name the same instance.
func resolveRelHandle(rc *RelCols, row Row, _, _ string, _ GraphMutator) uint64 {
	if rc.EdgeCol < 0 || rc.EdgeCol >= len(row) {
		return 0
	}
	switch h := row[rc.EdgeCol].(type) {
	case expr.IntegerValue:
		if h >= 0 {
			return uint64(h)
		}
	case expr.RelationshipValue:
		return h.ID
	}
	return 0
}

// applyToNode applies the configured property mutation to a node identified by
// its mutator-facing key.
//
// three assignment modes (single, merge, replace) × optional constraint enforcement
func (op *SetProperty) applyToNode(nodeKey string, row Row) error {
	if op.propertyKey != "" {
		// AST-eval path: when the IR carries a parsed expression for the
		// RHS, evaluate it per row. This handles SET n.num = n.num + 1,
		// SET n.name = a.name, and any other non-literal value.
		if op.valueEvalFn != nil {
			pv, isNull, hasValue, evalErr := op.valueEvalFn(row)
			if evalErr != nil {
				return evalErr
			}
			if isNull {
				// SET n.k = null is a removal; DelNodeProperty releases (rmp #2358).
				if err := op.mutator.DelNodeProperty(nodeKey, op.propertyKey); err != nil {
					return err
				}
				return nil
			}
			if !hasValue {
				return nil
			}
			// Released-then-reserved inside SetNodeProperty (rmp #2358).
			if serr := op.mutator.SetNodeProperty(nodeKey, op.propertyKey, pv); serr != nil {
				return serr
			}
			// Read-your-own-writes: refresh the row's NodeValue snapshot
			// so downstream RETURN n.<key> reads the freshly set value
			// instead of the pre-SET snapshot captured during the upstream
			// projection/upgrade. Closes List12 [1]/[2] and similar
			// SET-then-RETURN scenarios.
			op.refreshNodeRowProperties(row, pv)
			return nil
		}
		pv, parseErr := parsePropValueWithParams(op.valueExpr, op.params)
		if parseErr != nil {
			if errors.Is(parseErr, ErrPropertyValueIsNull) {
				// openCypher: SET n.k = null removes the property k from n.
				// DelNodeProperty releases (rmp #2358).
				if err := op.mutator.DelNodeProperty(nodeKey, op.propertyKey); err != nil {
					return err
				}
				return nil
			}
			return nil // non-literal expression: no-op for current IR
		}
		// Released-then-reserved inside SetNodeProperty (rmp #2358).
		if serr := op.mutator.SetNodeProperty(nodeKey, op.propertyKey, pv); serr != nil {
			return serr
		}
		op.refreshNodeRowProperties(row, pv)
		return nil
	}
	if op.merge {
		// SET n += {…}: each SetNodeProperty releases this node's own old value for
		// its key and reserves the new one, at the mutator choke point (rmp #2358).
		return setProps(op.mutator, &entityBinding{nodeKey: nodeKey}, propEntries(op.parsedMap, new([]PropEntry)))
	}
	// SET n = {…}: replace all properties. Every existing value is released by the
	// DelNodeProperty sweep below, which runs BEFORE any SetNodeProperty, so an
	// entry in the replacement map equal to the node's current value is not
	// rejected as its own duplicate (H-C, #1905) — the ordering is what preserves
	// that, now that enforcement is at the mutator (rmp #2358).
	// nodeClearKeys, not the raw present: see its rmp #2943 commentary.
	for k := range nodeClearKeys(op.mutator, nodeKey) {
		if err := op.mutator.DelNodeProperty(nodeKey, k); err != nil {
			return err
		}
	}
	return setProps(op.mutator, &entityBinding{nodeKey: nodeKey}, propEntries(op.parsedMap, new([]PropEntry)))
}

// applyToRelationship applies the configured property mutation to the bound
// relationship instance. Every per-pair write is mirrored to the per-instance
// by-handle store (dual-write, #1686) via setRelProp / delRelProp so a SET/
// REMOVE on one parallel edge maintains that edge's own properties without
// corrupting siblings; the by-handle write is a no-op when the instance has no
// resolvable stable handle (ent.relHandle == 0). Constraint enforcement is not
// performed for relationships (the constraint registry is node-label-scoped).
func (op *SetProperty) applyToRelationship(ent entityBinding, row Row) error {
	if op.propertyKey != "" {
		if op.valueEvalFn != nil {
			pv, isNull, hasValue, evalErr := op.valueEvalFn(row)
			if evalErr != nil {
				return evalErr
			}
			if isNull {
				if err := op.delRelProp(ent, op.propertyKey); err != nil {
					return err
				}
				return nil
			}
			if !hasValue {
				return nil
			}
			return op.setRelProp(ent, op.propertyKey, pv)
		}
		pv, parseErr := parsePropValueWithParams(op.valueExpr, op.params)
		if parseErr != nil {
			if errors.Is(parseErr, ErrPropertyValueIsNull) {
				// openCypher: SET r.k = null removes the property k from r.
				if err := op.delRelProp(ent, op.propertyKey); err != nil {
					return err
				}
				return nil
			}
			return nil // non-literal expression: no-op for current IR
		}
		return op.setRelProp(ent, op.propertyKey, pv)
	}
	if op.merge {
		// SET r += {…}: mutate — add/overwrite the listed keys, leave keys
		// absent from the map untouched.
		return setProps(op.mutator, &ent, propEntries(op.parsedMap, new([]PropEntry)))
	}
	// SET r = {…}: true openCypher REPLACE (#1687). Drop every existing
	// property on the edge that is absent from the map before writing the
	// new values, in lock-step on the per-pair store and (when a stable
	// handle is resolvable) the by-handle store — mirroring the node path
	// (applyToNode) and the SetAllProperties replace path. The deletions go
	// through delRelProp → DelEdgeProperty / DelEdgePropertyByHandle, each a
	// write of the statement's storage transaction, so a rolled-back statement
	// restores the cleared values exactly.
	keep := make(map[string]struct{}, len(op.parsedMap))
	for _, p := range op.parsedMap {
		keep[p.key] = struct{}{}
	}
	// The teardown enumerates the keys of the targeted instance's own slot, in
	// the raw present and in this transaction's view (relClearKeys, #2502,
	// #2943): the pair aggregate would also name keys only a parallel twin
	// carries, and reads route to the instance's own slot.
	for k := range relClearKeys(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle) {
		if _, ok := keep[k]; ok {
			continue
		}
		if err := op.delRelProp(ent, k); err != nil {
			return err
		}
	}
	return setProps(op.mutator, &ent, propEntries(op.parsedMap, new([]PropEntry)))
}

// setRelProp writes key=value to the bound relationship alone: the cell of its
// own slot, or the per-pair store for a handle-less slot (rmp #3137).
func (op *SetProperty) setRelProp(ent entityBinding, key string, value lpg.PropertyValue) error {
	return setRelPropByHandleOrPair(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle, key, value)
}

// delRelProp removes key from the bound relationship alone, under the rule of
// [setRelProp]; -properties is gated on the targeted instance's own cells
// (#2501, the SET-path residual of #2500).
func (op *SetProperty) delRelProp(ent entityBinding, key string) error {
	return delRelPropByHandleOrPair(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle, key)
}

// Close closes the child operator.
func (op *SetProperty) Close() error {
	return op.child.Close()
}

// setList is a run of SET items n.k1 = …, n.k2 = … on one variable, applied by one
// operator: the values are written together, so a list of n items does not write, and
// read back, the properties of the entity n times (rmp #4048).
//
// Its effect is that of the items one after the other. An item whose value could read
// what an earlier one wrote is evaluated after that write.
type setList struct {
	items []setItem
	// props are the values evaluated and not yet written, and keys their names.
	props []PropEntry
	keys  map[string]struct{}
}

type setItem struct {
	key         string
	valueExpr   string
	valueEvalFn ValueEvalFn
	// independent reports whether the value, over a row, is the same before and after
	// the properties pending are written. nil says it is not.
	independent SetIndependence
}

// SetIndependence reports whether the value of a SET item, evaluated over row, is the same
// before and after a write of the properties named by pending to any entity.
type SetIndependence func(row Row, pending map[string]struct{}) bool

// Append makes next, an operator for SET n.k = … over the rows of op, a part of op, which
// then does the work of both. It reports false, and changes nothing, when the two do not
// set single properties of the same variable. independent may be nil.
func (op *SetProperty) Append(next *SetProperty, independent SetIndependence) bool {
	if op.propertyKey == "" || next.propertyKey == "" || op.entityVar != next.entityVar {
		return false
	}
	if op.list == nil {
		op.list = &setList{
			items: []setItem{{key: op.propertyKey, valueExpr: op.valueExpr, valueEvalFn: op.valueEvalFn}},
			keys:  map[string]struct{}{},
		}
	}
	op.list.items = append(op.list.items, setItem{
		key: next.propertyKey, valueExpr: next.valueExpr, valueEvalFn: next.valueEvalFn, independent: independent,
	})
	return true
}

// applyList applies the items of op.list to ent, the entity of row.
func (op *SetProperty) applyList(ent *entityBinding, row Row) error {
	l := op.list
	l.props = l.props[:0]
	clear(l.keys)
	for i := range l.items {
		it := &l.items[i]
		if err := op.ctx.Err(); err != nil {
			return err // the list can be as long as the statement
		}
		_, again := l.keys[it.key]
		if len(l.props) > 0 && (again || it.independent == nil || !it.independent(row, l.keys)) {
			if err := op.writeList(ent, row); err != nil {
				return err
			}
		}
		pv, isNull, ok, err := op.itemValue(it, row)
		if err != nil || isNull {
			// The items before it are done first: their error is the one of the statement.
			if werr := op.writeList(ent, row); werr != nil {
				return werr
			}
		}
		switch {
		case err != nil:
			return err
		case isNull: // SET n.k = null is a removal
			if err := op.delProp(ent, it.key); err != nil {
				return err
			}
			op.refreshCells(ent, row)
		case ok:
			l.props = append(l.props, PropEntry{Key: it.key, Value: pv})
			l.keys[it.key] = struct{}{}
		}
	}
	return op.writeList(ent, row)
}

// itemValue evaluates it as applyToNode and applyToRelationship evaluate the only item of
// an operator.
func (op *SetProperty) itemValue(it *setItem, row Row) (pv lpg.PropertyValue, isNull, ok bool, err error) {
	if it.valueEvalFn != nil {
		return it.valueEvalFn(row)
	}
	pv, err = parsePropValueWithParams(it.valueExpr, op.params)
	if errors.Is(err, ErrPropertyValueIsNull) {
		return pv, true, false, nil
	}
	return pv, false, err == nil, nil // a non-literal expression is a no-op for the current IR
}

// writeList writes the values evaluated so far, and refreshes the cells of row.
func (op *SetProperty) writeList(ent *entityBinding, row Row) error {
	l := op.list
	if len(l.props) == 0 {
		return nil
	}
	err := setProps(op.mutator, ent, l.props)
	clear(l.props) // the values belong to the store now
	l.props = l.props[:0]
	clear(l.keys)
	if err != nil {
		return err
	}
	op.refreshCells(ent, row)
	return nil
}

func (op *SetProperty) delProp(ent *entityBinding, key string) error {
	if ent.isRel {
		return op.delRelProp(*ent, key)
	}
	return op.mutator.DelNodeProperty(ent.nodeKey, key)
}

// refreshCells gives the cells of row that hold ent its properties as they now are.
func (op *SetProperty) refreshCells(ent *entityBinding, row Row) {
	if ent.isRel {
		op.refreshRelRowProperties(row, *ent)
		refreshRelCells(row, op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle)
		return
	}
	refreshNodeCells(row, op.mutator, ent.nodeKey)
}

// refreshNodeRowProperties updates the row's NodeValue slot (when present)
// so a downstream RETURN n.<propertyKey> reads the freshly-set value
// instead of the snapshot captured by an upstream projection or
// IntegerValue→NodeValue upgrade. The Properties map is copied before
// mutation so other rows sharing the same map are not aliased.
//
// pv may be either an expr.Value (from valueEvalFn) or an
// lpg.PropertyValue (from parsePropValueWithParams). The latter is
// converted via lpgPropToExprBinding.
//
// No-op when the row slot is not a NodeValue (e.g. raw IntegerValue
// NodeID), an out-of-range column, or when the property value is null.
func (op *SetProperty) refreshNodeRowProperties(row Row, pv any) {
	if op.entityVar == "" || op.propertyKey == "" {
		return
	}
	colIdx, ok := op.schema[op.entityVar]
	if !ok || colIdx >= len(row) {
		return
	}
	nv, isNode := row[colIdx].(expr.NodeValue)
	if !isNode {
		return
	}
	var val expr.Value
	switch t := pv.(type) {
	case expr.Value:
		val = t
	case lpg.PropertyValue:
		v, okConv := lpgPropToExprBinding(t)
		if !okConv {
			return
		}
		val = v
	default:
		return
	}
	props := make(expr.MapValue, len(nv.Properties)+1)
	for k, v := range nv.Properties {
		props[k] = v
	}
	if expr.IsNull(val) {
		delete(props, op.propertyKey)
	} else {
		props[op.propertyKey] = val
	}
	nv.Properties = props
	row[colIdx] = nv
}

// refreshRelRowProperties updates the row's RelationshipValue slot (when
// present) from the authoritative post-write graph state, so a downstream
// `RETURN r.<key>` / `properties(r)` in the SAME statement observes
// read-your-own-writes.
//
// It is the relationship counterpart of [SetProperty.refreshNodeRowProperties]
// and it exists for the same reason: a row slot materialised by a WRITE clause
// (CREATE / MERGE) or by an upstream projection carries a property snapshot
// taken BEFORE this SET, and a projection reading that slot never consults the
// graph again. Without the refresh, `MERGE (a)-[r:T]->(b) SET r.since = 2020
// RETURN r.since` returned null even though the write was durably applied and a
// following `MATCH` reported 2020 (rmp #2705). The node arm has always had this
// refresh, which is why the same clause landed for `SET a.since = 1` and read
// back stale for `SET r.since = 2020`.
//
// The whole map is rebuilt rather than the single key patched, because a
// REPLACE (`SET r = {…}`) and a SET-to-null both remove keys, and because the
// authoritative post-write map is one mutator call away. It mirrors
// [SetAllProperties.refreshRowEntity] — including its routing rule: the cells
// of the instance's OWN slot when a slot carries its handle, an empty map
// included, and the per-pair store otherwise, which is exactly how reads route
// ([relInstanceProps]). Refreshing from the aggregate would leak a parallel
// twin's keys into this row's snapshot (#2502).
//
// No-op when the slot holds a raw IntegerValue edge id (a projection re-reads
// the graph live for that shape), or when the column is out of range.
func (op *SetProperty) refreshRelRowProperties(row Row, ent entityBinding) {
	colIdx, ok := op.schema[op.entityVar]
	if !ok || colIdx >= len(row) {
		return
	}
	rv, isRel := row[colIdx].(expr.RelationshipValue)
	if !isRel {
		return
	}
	rv.Properties = lpgPropsToMapValue(relInstanceProps(op.mutator, ent.relSrcKey, ent.relDstKey, ent.relHandle))
	row[colIdx] = rv
}

// ─────────────────────────────────────────────────────────────────────────────
// SetLabels
// ─────────────────────────────────────────────────────────────────────────────

// SetLabels adds one or more labels to an already-bound node per input row.
//
// Attaching a label puts the node under every UNIQUE constraint declared on that
// label, so the operator reserves the node's current value for each constrained
// property before it writes — see cypher/exec/label_constraints.go. Enforcement
// is inert unless a UNIQUE constraint is registered.
//
// SetLabels is NOT safe for concurrent use.
type SetLabels struct {
	child   Operator
	mutator GraphMutator
	ctx     context.Context     //nolint:containedctx // stored for per-Next ctx check
	reg     *ConstraintRegistry // nil means no constraint enforcement
	mgr     *index.Manager      // secondary unique-index source; may be nil
	schema  map[string]int
	nodeVar string
	labels  []string

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewSetLabels creates a SetLabels operator.
func NewSetLabels(
	nodeVar string,
	labels []string,
	schema map[string]int,
	child Operator,
	mutator GraphMutator,
) *SetLabels {
	lb := make([]string, len(labels))
	copy(lb, labels)
	return &SetLabels{
		nodeVar: nodeVar,
		labels:  lb,
		schema:  schema,
		child:   child,
		mutator: mutator,
	}
}

// WithConstraints attaches the constraint registry and index manager so
// SetLabels enforces the UNIQUE constraints the added labels bring into play.
// Returns op for chaining.
func (op *SetLabels) WithConstraints(reg *ConstraintRegistry, mgr *index.Manager) *SetLabels {
	op.reg = reg
	op.mgr = mgr
	return op
}

// Init initialises the operator and its child.
func (op *SetLabels) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.child.Init(ctx)
}

// Next pulls one row from the child and adds the specified labels.
func (op *SetLabels) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}

	childRow, ok, err := nextRow(op.child, &op.pull)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	nodeID, err := op.resolveNodeID(op.nodeVar, childRow)
	if err != nil {
		if errors.Is(err, errSetNullTarget) {
			*out = childRow
			return true, nil
		}
		return false, fmt.Errorf("exec: SetLabels %q: %w", op.nodeVar, err)
	}
	nodeKey, resolved := op.mutator.ResolveNodeLabel(nodeID)
	if !resolved {
		return false, fmt.Errorf("exec: SetLabels: cannot resolve NodeID %d", nodeID)
	}

	// UNIQUE is reserved inside the label write, at the mutator choke point
	// (rmp #2358). The violation is returned UNWRAPPED so errors.Is / errors.As
	// reach the typed *ConstraintViolationError, exactly as the property path
	// does; only a genuine write failure is wrapped.
	if err := setNodeLabels(op.mutator, nodeKey, op.labels); err != nil {
		if isConstraintViolation(err) {
			return false, err
		}
		return false, fmt.Errorf("exec: SetLabels SetNodeLabel: %w", err)
	}
	refreshNodeCells(childRow, op.mutator, nodeKey)

	*out = childRow
	return true, nil
}

// resolveNodeID extracts the NodeID from the column at varName.
func (op *SetLabels) resolveNodeID(varName string, row Row) (graph.NodeID, error) {
	colIdx, ok := op.schema[varName]
	if !ok {
		return 0, fmt.Errorf("variable %q not in schema", varName)
	}
	if colIdx >= len(row) {
		return 0, fmt.Errorf("column %d out of range (row len %d)", colIdx, len(row))
	}
	if row[colIdx] == nil || expr.IsNull(row[colIdx]) {
		return 0, errSetNullTarget
	}
	iv, ok := row[colIdx].(expr.IntegerValue)
	if !ok {
		// Attempt NodeValue (when the row carries a full NodeValue from a scan).
		if nv, ok2 := row[colIdx].(expr.NodeValue); ok2 {
			return graph.NodeID(nv.ID), nil
		}
		return 0, fmt.Errorf("variable %q is not IntegerValue/NodeValue (got %T)", varName, row[colIdx])
	}
	return graph.NodeID(iv), nil
}

// Close closes the child operator.
func (op *SetLabels) Close() error {
	return op.child.Close()
}
