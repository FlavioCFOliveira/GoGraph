package exec

// create_relationship.go — CreateRelationship write operator (task-270).
//
// CreateRelationship resolves two already-bound node variables from the
// current row, calls AddEdge on the underlying graph, attaches a type label
// and properties to the new edge, and optionally binds a relationship variable
// to the new edge's identity (encoded as a RelationshipValue).
//
// # Variable resolution
//
// startVar and endVar are column names whose values in the current row are
// expected to be expr.IntegerValue-encoded NodeIDs (as emitted by
// CreateNode and AllNodesScan). The schema map provided at construction
// time translates variable name → column index.
//
// # Concurrency
//
// CreateRelationship is NOT safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// CreateRelationship creates a new directed edge per input row between two
// already-bound nodes.
//
// CreateRelationship is NOT safe for concurrent use.
type CreateRelationship struct {
	child       Operator
	mutator     GraphMutator
	ctx         context.Context //nolint:containedctx // stored for per-Next ctx check
	propsExprFn PropsEvalFn     // nil when all properties are literals
	schema      map[string]int  // variable name → column index
	startVar    string
	endVar      string
	relVar      string
	relType     string
	propsMap    ast.Expression
	props       []propLiteral

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewCreateRelationship creates a CreateRelationship operator.
//
// startVar and endVar are the variable names (column indices are looked up in
// schema) of the source and destination nodes. relVar is the variable name
// bound to the new relationship (may be empty). relType is the relationship
// type label. properties is the parsed property map: nil when absent, a
// *ast.MapLiteral, or a *ast.Parameter for a whole-map parameter (resolved by
// [CreateRelationship.WithParams]). schema maps currently bound variable names
// to their column indices.
func NewCreateRelationship(
	startVar, endVar, relVar, relType string,
	properties ast.Expression,
	schema map[string]int,
	child Operator,
	mutator GraphMutator,
) (*CreateRelationship, error) {
	props, err := propMapDeferred(properties)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateRelationship: parse properties %q: %w", propMapText(properties), err)
	}
	return &CreateRelationship{
		startVar: startVar,
		endVar:   endVar,
		relVar:   relVar,
		relType:  relType,
		propsMap: properties,
		props:    props,
		schema:   schema,
		child:    child,
		mutator:  mutator,
	}, nil
}

// WithPropsEvalFn attaches a per-row property evaluator. See [CreateNode.WithPropsEvalFn].
func (op *CreateRelationship) WithPropsEvalFn(fn PropsEvalFn) *CreateRelationship {
	op.propsExprFn = fn
	return op
}

// WithParams re-resolves the property map with the supplied query parameters
// for $name substitution. Returns op for chaining.
func (op *CreateRelationship) WithParams(params map[string]expr.Value) (*CreateRelationship, error) {
	if len(params) == 0 {
		return op, nil
	}
	props, err := propMapWithParams(op.propsMap, params, false)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateRelationship: parse properties %q: %w", propMapText(op.propsMap), err)
	}
	op.props = props
	return op, nil
}

// Init initialises the operator and its child.
func (op *CreateRelationship) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.child.Init(ctx)
}

// Next pulls one row from the child, resolves the endpoint NodeIDs, creates
// the edge, and appends an optional RelationshipValue column.
func (op *CreateRelationship) Next(out *Row) (bool, error) {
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

	srcID, err := op.resolveNodeID(op.startVar, childRow)
	if err != nil {
		if errors.Is(err, errNullEndpoint) {
			// Null endpoint (typically from OPTIONAL MATCH): propagate
			// the row unchanged, leaving the relationship variable
			// (if any) at NULL.
			*out = nullRowWithRel(childRow, op.relVar)
			return true, nil
		}
		return false, fmt.Errorf("exec: CreateRelationship start: %w", err)
	}
	dstID, err := op.resolveNodeID(op.endVar, childRow)
	if err != nil {
		if errors.Is(err, errNullEndpoint) {
			*out = nullRowWithRel(childRow, op.relVar)
			return true, nil
		}
		return false, fmt.Errorf("exec: CreateRelationship end: %w", err)
	}

	srcLabel, srcOK := op.mutator.ResolveNodeLabel(srcID)
	dstLabel, dstOK := op.mutator.ResolveNodeLabel(dstID)
	if !srcOK {
		return false, fmt.Errorf("exec: CreateRelationship: cannot resolve src NodeID %d", srcID)
	}
	if !dstOK {
		return false, fmt.Errorf("exec: CreateRelationship: cannot resolve dst NodeID %d", dstID)
	}

	// AddEdgeH allocates a stable per-edge handle and stamps it onto the
	// adjacency slot. Storage is a directed multigraph (rmp #3072), so each
	// CREATE is a distinct slot with a distinct handle, and the read path
	// resolves this CREATE's type/properties by `handle` — an identity that
	// survives the deletion of a parallel sibling, unlike the positional
	// CSR-slot index the old read path re-derived. Every AddEdgeH that
	// returns here stamped its handle on a real slot, which is why the
	// emitted row's identity (below) is this handle.
	actualSrcID, actualDstID, handle, err := op.mutator.AddEdgeH(srcLabel, dstLabel, 0)
	if err != nil {
		return false, fmt.Errorf("exec: CreateRelationship AddEdge: %w", err)
	}
	if op.relType != "" {
		if err := op.mutator.SetEdgeLabel(srcLabel, dstLabel, op.relType); err != nil {
			return false, err
		}
	}
	// Bump the Cypher CREATE-multiplicity counter for the pair —
	// `MATCH (a:A),(b:B) MERGE (a)-[r:T]->(b) RETURN count(r)` must
	// see one row per CREATE statement (Merge5 [3]).
	instanceIdx := op.mutator.IncEdgeCreateCount(srcLabel, dstLabel)
	if op.relType != "" {
		if err := op.mutator.SetEdgeLabelAt(srcLabel, dstLabel, instanceIdx, op.relType); err != nil {
			return false, err
		}
		if err := op.mutator.SetEdgeLabelByHandle(srcLabel, dstLabel, handle, op.relType); err != nil {
			return false, err
		}
	}

	props, mErr := mergeProps(op.props, op.propsExprFn, childRow)
	if mErr != nil {
		return false, mErr
	}

	// Each property is written to THIS relationship only, by its handle: its
	// value is the cell of the relationship's adjacency slot, the one home of an
	// edge property (rmp #3137). A per-pair write would fan the value out onto
	// every parallel relationship of the pair.
	for _, p := range props {
		if err := op.mutator.SetEdgePropertyAt(srcLabel, dstLabel, instanceIdx, p.key, p.value); err != nil {
			return false, fmt.Errorf("exec: CreateRelationship SetEdgePropertyAt %q: %w", p.key, err)
		}
		if err := setRelPropByHandleOrPair(op.mutator, srcLabel, dstLabel, handle, p.key, p.value); err != nil {
			return false, fmt.Errorf("exec: CreateRelationship SetEdgeProperty %q: %w", p.key, err)
		}
	}

	if op.relVar == "" {
		*out = childRow
		return true, nil
	}

	// Mirror the just-set properties onto the emitted RelationshipValue
	// so a following `RETURN r.prop` reads the value through the row
	// binding without an extra graph round-trip. The keys map onto
	// expr.Value via lpgPropertyValueToExpr; for now propagate the
	// well-typed scalars directly via the small set we know about
	// (string/int/float/bool — temporals retain their SOH-tagged form
	// when round-tripped through the graph, so a fresh read would
	// reconstruct them, but the per-row binding does not).
	relProps := make(expr.MapValue, len(props))
	for _, p := range props {
		if v, ok := lpgPropToExprBinding(p.value); ok {
			relProps[p.key] = v
		}
	}
	// ID is the STABLE PER-EDGE HANDLE this CREATE just allocated — the same
	// identity the by-handle label/property writes above recorded under, and
	// the one a later MATCH of this edge resolves from its adjacency slot.
	//
	// It used to be a synthetic `src<<32|dst` packing, which broke two
	// contracts at once (rmp #2705). Every consumer of a post-projection
	// relationship binding reads this field AS the handle — [resolveEntity]
	// in set.go, its whole-entity twin in set_all.go, remove.go, and the
	// MERGE outer-target resolvers — so a standalone `SET r.k` / `REMOVE r.k`
	// on a CREATE-bound variable mirrored its write into an ORPHAN by-handle
	// entry keyed by the packing, while the read path routed exclusively to the
	// real handle and reported null: a silent lost write. And `id(r)`
	// returns this field verbatim, so it disagreed with the `id(r)` the same
	// relationship reports through MATCH.
	//
	// Two parallel CREATEs between the same ordered pair also shared one
	// packed value and therefore compared EQUAL under
	// [expr.RelationshipValue.Equal] / Hash, so DISTINCT collapsed two
	// distinct relationships into one. Distinct handles separate them.
	rel := expr.RelationshipValue{
		ID:         handle,
		StartID:    uint64(actualSrcID),
		EndID:      uint64(actualDstID),
		Type:       op.relType,
		Properties: relProps,
	}
	newRow := make(Row, len(childRow)+1)
	copy(newRow, childRow)
	newRow[len(childRow)] = rel
	*out = newRow
	return true, nil
}

// resolveNodeID extracts the NodeID stored at the column position of varName.
// The bound value may be either an IntegerValue (the canonical encoding the
// physical operators emit) or a NodeValue (the form a projection alias
// carries after `WITH n AS a` — node values flow through unchanged). Both
// are accepted; other kinds raise the type error.
func (op *CreateRelationship) resolveNodeID(varName string, row Row) (graph.NodeID, error) {
	colIdx, ok := op.schema[varName]
	if !ok {
		return 0, fmt.Errorf("variable %q not in schema", varName)
	}
	if colIdx >= len(row) {
		return 0, fmt.Errorf("variable %q column index %d out of range (row len %d)", varName, colIdx, len(row))
	}
	switch val := row[colIdx].(type) {
	case expr.IntegerValue:
		return graph.NodeID(val), nil
	case expr.NodeValue:
		return graph.NodeID(val.ID), nil
	}
	if expr.IsNull(row[colIdx]) {
		// OPTIONAL-MATCH-bound or otherwise null receiver: signal the
		// caller to skip the relationship creation gracefully.
		return 0, errNullEndpoint
	}
	return 0, fmt.Errorf("variable %q is not an IntegerValue (got %T)", varName, row[colIdx])
}

// errNullEndpoint signals that a CreateRelationship endpoint variable
// resolved to NULL — callers convert this to "skip this row" rather than
// surfacing it as a hard error, matching the openCypher semantics of
// `CREATE (a)-[:T]->(b)` after an OPTIONAL MATCH that did not bind a/b.
var errNullEndpoint = fmt.Errorf("create relationship: endpoint is null")

// nullRowWithRel returns a copy of childRow extended by one column
// holding NULL when the operator binds a relationship variable, or the
// original row unchanged otherwise.
func nullRowWithRel(childRow Row, relVar string) Row {
	if relVar == "" {
		return childRow
	}
	r := make(Row, len(childRow)+1)
	copy(r, childRow)
	r[len(childRow)] = expr.Null
	return r
}

// Close closes the child operator.
func (op *CreateRelationship) Close() error {
	return op.child.Close()
}

// lpgPropToExprBinding converts an [lpg.PropertyValue] into the
// corresponding [expr.Value] for a row-binding payload. It mirrors the
// SOH-tagged temporal decoding handled by cypher/api.go's
// lpgPropToExpr / decodeTemporalString — duplicated here so the
// CreateRelationship operator can populate the RelationshipValue.
// Properties map without importing the cypher package (which would
// be a cycle).
func lpgPropToExprBinding(pv lpg.PropertyValue) (expr.Value, bool) {
	switch pv.Kind() {
	case lpg.PropString:
		if s, ok := pv.String(); ok {
			if v, decoded := decodeTemporalBinding(s); decoded {
				return v, true
			}
			return expr.StringValue(s), true
		}
	case lpg.PropInt64:
		if i, ok := pv.Int64(); ok {
			return expr.IntegerValue(i), true
		}
	case lpg.PropFloat64:
		if f, ok := pv.Float64(); ok {
			return expr.FloatValue(f), true
		}
	case lpg.PropBool:
		if b, ok := pv.Bool(); ok {
			return expr.BoolValue(b), true
		}
	case lpg.PropList:
		if elems, ok := pv.List(); ok {
			lv := make(expr.ListValue, 0, len(elems))
			for _, el := range elems {
				if v, ok2 := lpgPropToExprBinding(el); ok2 {
					lv = append(lv, v)
				}
			}
			return lv, true
		}
	}
	return nil, false
}

// exprMapFromLPGProps converts an [lpg.PropertyValue] map (as returned by the
// mutator's EdgeProperties / EdgePropertiesByHandle) into an [expr.MapValue]
// suitable for a deleted-row RelationshipValue snapshot, skipping any value
// that does not convert. It returns nil for an empty input so the row marker
// carries no Properties map. Shared by the DELETE operators to build the
// pre-removal property view of a bound relationship instance.
func exprMapFromLPGProps(raw map[string]lpg.PropertyValue) expr.MapValue {
	if len(raw) == 0 {
		return nil
	}
	out := make(expr.MapValue, len(raw))
	for k, pv := range raw {
		if v, ok := lpgPropToExprBinding(pv); ok {
			out[k] = v
		}
	}
	return out
}

// decodeTemporalBinding mirrors cypher/api.go's decodeTemporalString:
// recognises the SOH-range tag introduced by
// cypher/exec/temporal_literal.go and returns the matching temporal
// Value. Returns (nil, false) when s does not start with a recognised
// tag byte.
func decodeTemporalBinding(s string) (expr.Value, bool) {
	if len(s) < 2 {
		return nil, false
	}
	body := s[1:]
	switch s[0] {
	case 0x01:
		if v, err := expr.ParseDate(body); err == nil {
			return v, true
		}
	case 0x02:
		if v, err := expr.ParseLocalDateTime(body); err == nil {
			return v, true
		}
		if b, ok := legacyExpandedYearBody(body); ok {
			if v, err := expr.ParseLocalDateTime(b); err == nil {
				return v, true
			}
		}
	case 0x03:
		if v, err := expr.ParseDateTime(body); err == nil {
			return v, true
		}
		if b, ok := legacyExpandedYearBody(body); ok {
			if v, err := expr.ParseDateTime(b); err == nil {
				return v, true
			}
		}
	case 0x04:
		if v, err := expr.ParseLocalTime(body); err == nil {
			return v, true
		}
	case 0x05:
		if v, err := expr.ParseTime(body); err == nil {
			return v, true
		}
	case 0x06:
		if v, err := expr.ParseDuration(body); err == nil {
			return v, true
		}
	}
	return nil, false
}

// legacyExpandedYearBody returns body with an ISO-8601 expanded-year sign prepended when it starts
// with five or more digits followed by '-'. Before rmp #3185 a LocalDateTime or
// DateTime with a year above 9999 was stored without that sign, which the
// parsers reject; this lets such previously stored values read back as the
// temporal they are.
func legacyExpandedYearBody(body string) (string, bool) {
	n := 0
	for n < len(body) && body[n] >= '0' && body[n] <= '9' {
		n++
	}
	if n < 5 || n >= len(body) || body[n] != '-' {
		return "", false
	}
	return "+" + body, true
}
