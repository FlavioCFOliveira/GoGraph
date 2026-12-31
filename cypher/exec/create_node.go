package exec

// create_node.go — CreateNode write operator (task-269).
//
// CreateNode is a Volcano write operator that, for every row produced by its
// child, creates a new graph node, attaches labels and properties, and binds
// the new node's NodeID to a new column in the row. When no NodeVar is given
// the row passes through without extension.
//
// # Node key generation
//
// lpg.Graph[string, float64] uses arbitrary strings as user-facing node
// identifiers. Cypher CREATE does not require a user-visible stable key;
// the runtime only needs a NodeID to refer to the node downstream. We
// generate a unique string key per created node using a monotonic counter
// embedded in the operator. The generated key has the form
// "__cx_<hex>" and is stored as a hidden internal key; downstream
// operators reference the node by the emitted NodeID (IntegerValue), not
// by the string key.
//
// The counter is process-local; across process restarts it would reset to
// zero and collide with __cx_<hex> keys interned by an earlier process and
// reloaded via WAL / snapshot recovery. To defend against that, the first
// CreateNode.Init in each process seeds the counter from the maximum
// __cx_<hex> suffix present in the mapper, advancing it via a CAS loop. The
// seed runs once per process (sync.Once) so the O(N) cost is amortised.
//
// # Side effects
//
// Each Next call performs one AddNode + N×SetNodeLabel + M×SetNodeProperty.
//
// # Concurrency
//
// CreateNode is NOT safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalprop"
)

// ErrPropertyValueIsNull is the sentinel returned by [parsePropValue] when
// the value is the literal "null". By openCypher semantics, assigning null
// to a property removes it (or never sets it for a fresh node), so callers
// that catch this sentinel must skip the property entirely rather than
// surface a parse error.
var ErrPropertyValueIsNull = errors.New("exec: property value is null (skip)")

// ErrNestedPropertyValue is returned when a property value is a nested
// collection — a list containing a list or a map. openCypher restricts a
// property value to a primitive or a flat list of primitives; a nested
// collection is InvalidPropertyType. Unlike a non-literal expression (which is
// deferred to a runtime PropsEvalFn), this sentinel is a hard, fail-stop error:
// the CREATE/MERGE literal builders re-raise it rather than silently skipping
// the property, so an invalid value is never stored (the storage layer cannot
// serialise a nested PropList) and never silently dropped (audit 2026-07-13
// security F3).
var ErrNestedPropertyValue = errors.New("exec: InvalidPropertyType: a nested list or map is not a valid property value")

// ErrNullListElement is returned when a property value is a list with a null
// element. openCypher 9 restricts a property value to a primitive or a list of
// primitives, and null is not a primitive value; TCK Set1 [10] classifies an
// unstorable list as InvalidPropertyType, and Neo4j documents that a stored list
// cannot contain null. Like [ErrNestedPropertyValue] it is a hard, fail-stop
// error on every write path (rmp #2941): the statement fails and nothing is
// written. Before it existed, SET treated such a list as a silent no-op that
// kept the old value, and the CREATE/MERGE literal path stored the list with its
// nulls removed.
var ErrNullListElement = errors.New("exec: InvalidPropertyType: a list containing null is not a valid property value")

// ErrEntityPropertyValue is returned when a property value is a node, a
// relationship or a path, or a list holding one. openCypher 9 restricts a
// property value to a primitive, a temporal value or a list of those, so an
// entity is InvalidPropertyType; like [ErrNullListElement] it is a hard,
// fail-stop error on every write path (rmp #2958).
var ErrEntityPropertyValue = errors.New("exec: InvalidPropertyType: a node, relationship or path is not a valid property value")

// ErrUnsupportedPropertyValue is returned for a value kind that has no
// property encoding and is none of the kinds the other refusals name (rmp
// #2958), and for a date or a local date-time that no constructor builds and
// that the store could only change, such as an expr.DateValue of February 30
// (rmp #4000).
var ErrUnsupportedPropertyValue = errors.New("exec: InvalidPropertyType: the value kind is not a valid property value")

// isInvalidPropertyValueErr reports whether err is one of the hard
// InvalidPropertyType refusals a literal or parameter value can earn:
// [ErrNestedPropertyValue], [ErrNullListElement], [ErrEntityPropertyValue] or
// [ErrUnsupportedPropertyValue]. The literal builders use it to tell a refusal,
// which fails the statement, from a non-literal expression, which is deferred
// to a runtime evaluator.
func isInvalidPropertyValueErr(err error) bool {
	return errors.Is(err, ErrNestedPropertyValue) || errors.Is(err, ErrNullListElement) ||
		errors.Is(err, ErrEntityPropertyValue) || errors.Is(err, ErrUnsupportedPropertyValue)
}

// exprValueToProperty converts a non-null runtime value to the property value
// the write paths store, or refuses it with one of the InvalidPropertyType
// sentinels. It accepts the kinds openCypher 9 allows as a property — a
// primitive, a temporal value, or a list of those — and encodes a temporal
// value exactly as the literal path does ([parseTemporalLiteral]) and as
// cypher.exprValueToLPGProp does, so `SET n += {k: $date}` stores what
// `SET n.k = $date` stores.
//
// Every other kind is refused, never skipped: a map or a nested list
// ([ErrNestedPropertyValue]), an entity ([ErrEntityPropertyValue]), a list with
// a null element ([ErrNullListElement]). Before rmp #2958 the map-ingestion
// paths dropped a temporal or an unconvertible entry and reported success, and
// on the REPLACE form still cleared every key the entity carried.
func exprValueToProperty(v expr.Value) (lpg.PropertyValue, error) {
	if lst, ok := v.(expr.ListValue); ok {
		return exprListToLPGList(lst)
	}
	return exprScalarToProperty(v)
}

// exprScalarToProperty is [exprValueToProperty] for a value that is not a list.
func exprScalarToProperty(v expr.Value) (lpg.PropertyValue, error) {
	switch x := v.(type) {
	case expr.StringValue:
		return lpg.StringValue(string(x)), nil
	case expr.IntegerValue:
		return lpg.Int64Value(int64(x)), nil
	case expr.FloatValue:
		return lpg.Float64Value(float64(x)), nil
	case expr.BoolValue:
		return lpg.BoolValue(bool(x)), nil
	case expr.DateValue, expr.LocalDateTimeValue, expr.DateTimeValue,
		expr.LocalTimeValue, expr.TimeValue, expr.DurationValue:
		pv, ok := temporalprop.Property(x)
		if !ok {
			return lpg.PropertyValue{}, ErrUnsupportedPropertyValue
		}
		return pv, nil
	case expr.PointValue:
		return lpg.PointValue(lpg.Point{SRID: x.SRID, X: x.X, Y: x.Y, Z: x.Z}), nil
	case expr.ListValue, expr.MapValue:
		return lpg.PropertyValue{}, ErrNestedPropertyValue
	case expr.NodeValue, *expr.LazyNodeValue, expr.RelationshipValue, *expr.LazyRelationshipValue, expr.PathValue:
		return lpg.PropertyValue{}, ErrEntityPropertyValue
	default:
		return lpg.PropertyValue{}, ErrUnsupportedPropertyValue
	}
}

// synthKeyPrefix is the fixed prefix of every synthetic node key produced by
// [CreateNode.freshNodeKey]. Kept as a constant so the sequence-seeding scan in
// [maxSynthKeySuffix] and the formatter in [CreateNode.freshNodeKey] cannot
// drift apart.
const synthKeyPrefix = synthkey.Prefix

// mergeKeyInfix is the extra segment [Merge.freshNodeKey] inserts between
// synthKeyPrefix and the hex counter, so merge-created keys take the form
// "__cx_merge_<hex>" while CreateNode keys are "__cx_<hex>". Both operators
// draw from the target graph's [lpg.KeySequence]; the infix only distinguishes
// the originating operator. [parseSynthKeySuffix] strips it so the seeding scan
// advances the sequence past keys minted by EITHER operator on recovery.
const mergeKeyInfix = "merge_"

// CreateNode creates a new graph node per input row, sets its labels and
// properties, and appends the new NodeID as a new column.
//
// CreateNode is NOT safe for concurrent use.
type CreateNode struct {
	child       Operator
	mutator     GraphMutator
	ctx         context.Context       //nolint:containedctx // stored for per-Next ctx check
	propsExprFn PropsEvalFn           // nil when all properties are literals; evaluated per row otherwise
	params      map[string]expr.Value // query parameters for $name substitution
	reg         *ConstraintRegistry   // nil means no enforcement
	mgr         *index.Manager        // nil when reg is nil
	nodeVar     string
	propsMap    ast.Expression // parsed property map (nil, *ast.MapLiteral or *ast.Parameter), retained for WithParams
	labels      []string
	props       []propLiteral // parsed once from the properties string
	// childRow is the scratch [Row] handed to the child on every [CreateNode.Next].
	//
	// It is a field rather than a local for one reason: a local's address escapes
	// through the child's interface call, so `var childRow Row` heap-allocated a
	// fresh 24-byte slice header on EVERY Next. Measured (rmp #2339,
	// -memprofilerate=1 over 200 000 commits of
	// BenchmarkWriteScaling/mem/writers=1) that was 3 objects and 72 B per commit
	// — Next runs three times per statement — and the single heaviest allocating
	// line in this package. Taking the address of a field on the already-heap
	// operator costs nothing.
	//
	// Reusing it is sound because CreateNode is not safe for concurrent use (one
	// operator tree per statement) and because the operator contract is that
	// Next REPLACES *out rather than appending into it — no operator in this
	// package reads or extends the row it is handed. Next also clears the field
	// on the branch that hands the child's row straight out, so the caller's row
	// and this scratch never alias past the return.
	childRow Row
	// propScratch is the conversion buffer of the one-write creation
	// ([addNodeWith]), reused across rows.
	propScratch []PropEntry
}

// propLiteral is a pre-parsed key/value pair from a literal property map
// expression like {name: "Alice", age: 30}.
type propLiteral struct {
	value lpg.PropertyValue
	key   string
}

// PropEntry is an exported key/value pair for use by external plan builders
// (api.go) that construct dynamic property evaluators. It mirrors propLiteral
// but carries exported fields so the physical builder can return values from
// a PropsEvalFn without requiring propLiteral to be exported.
type PropEntry struct {
	Value lpg.PropertyValue
	Key   string
}

// PropsEvalFn is a per-row property evaluator closure. It receives the current
// row and returns a slice of (key, value) pairs produced by evaluating the
// property-map AST expressions against the row's bound variables. Any entry
// whose evaluation yields Null is omitted (openCypher: assigning null to a
// property is a no-op on a fresh node).
//
// It returns a non-nil error to fail-stop the statement — a runtime evaluation
// error, or a value that is not a valid property (a map or nested collection,
// InvalidPropertyType) — rather than silently dropping the entry (audit
// 2026-07-13 security F3 / fail-stop mandate).
//
// The closure is constructed once by the physical plan builder and captures
// the schema, function registry, and query parameters.
type PropsEvalFn func(row Row) ([]PropEntry, error)

// NewCreateNode creates a CreateNode operator.
//
// nodeVar is the variable name bound to the new node (may be empty if the node
// is not referenced downstream). labels is the ordered list of labels to
// attach. properties is the parsed property map: nil when absent, a
// *ast.MapLiteral, or a *ast.Parameter for a whole-map parameter
// (`CREATE (n $props)`, resolved by [CreateNode.WithParams]). Its literal
// values are resolved once during construction; its keys are used verbatim.
// mutator is the graph write surface.
func NewCreateNode(
	nodeVar string,
	labels []string,
	properties ast.Expression,
	child Operator,
	mutator GraphMutator,
) (*CreateNode, error) {
	lb := make([]string, len(labels))
	copy(lb, labels)
	props, err := propMapDeferred(properties)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateNode: parse properties %q: %w", propMapText(properties), err)
	}
	return &CreateNode{
		nodeVar:  nodeVar,
		labels:   lb,
		propsMap: properties,
		props:    props,
		child:    child,
		mutator:  mutator,
	}, nil
}

// WithParams attaches query parameters for $name substitution in property
// expressions. Re-resolves the property map with the supplied params.
// Returns op for chaining.
func (op *CreateNode) WithParams(params map[string]expr.Value) (*CreateNode, error) {
	if len(params) == 0 {
		return op, nil
	}
	props, err := propMapWithParams(op.propsMap, params, false)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateNode: parse properties %q: %w", propMapTextAsWritten(op.propsMap, params), err)
	}
	op.params = params
	op.props = props
	return op, nil
}

// WithConstraints attaches a ConstraintRegistry and index.Manager to the
// operator for pre-write enforcement. Both must be non-nil. Returns op for
// chaining.
func (op *CreateNode) WithConstraints(reg *ConstraintRegistry, mgr *index.Manager) *CreateNode {
	op.reg = reg
	op.mgr = mgr
	return op
}

// WithPropsEvalFn attaches a per-row property evaluator. When fn is non-nil it
// is called on every Next invocation and its results are merged with the
// statically parsed props (literal values). Dynamic results take precedence
// over same-keyed literal values, allowing the property map to contain a mix
// of literals and expression-valued entries.
func (op *CreateNode) WithPropsEvalFn(fn PropsEvalFn) *CreateNode {
	op.propsExprFn = fn
	return op
}

// Init initialises the operator and its child, and seeds the target graph's
// key sequence once per graph ([seedNodeKeySequence]).
func (op *CreateNode) Init(ctx context.Context) error {
	op.ctx = ctx
	seedNodeKeySequence(op.mutator)
	return op.child.Init(ctx)
}

// Next pulls one row from the child, creates a node, and appends the NodeID
// column. Returns (true, nil) when a row was produced, (false, nil) at
// end-of-stream, (false, err) on error.
func (op *CreateNode) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}

	// Into the operator's own scratch, not a local: see [CreateNode.childRow].
	ok, err := op.child.Next(&op.childRow)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	childRow := op.childRow

	props, err := mergeProps(op.props, op.propsExprFn, childRow)
	if err != nil {
		return false, err
	}

	// UNIQUE is reserved inside SetNodeProperty, at the mutator choke point
	// (rmp #2358). The labels are attached BEFORE any property is written
	// ([addNodeWith]), so the property write sees the node's full label set and
	// reserves under exactly the constraints the new node is subject to. A
	// violation aborts the statement, and the storage abort (the paged engine
	// writes the node, its labels and its properties as one record version)
	// removes the partially built node, so the CREATE is still
	// all-or-nothing.
	nodeKey := op.freshNodeKey()
	nodeID, err := addNodeWith(op.mutator, nodeKey, op.labels, props, &op.propScratch)
	if err != nil {
		return false, err
	}

	// Build output row: child columns + optional NodeID column.
	if op.nodeVar == "" {
		// Hand the child's row out and drop this operator's reference to it, so
		// the caller's row and the scratch cannot alias past the return.
		op.childRow = nil
		*out = childRow
		return true, nil
	}

	newRow := make(Row, len(childRow)+1)
	copy(newRow, childRow)
	newRow[len(childRow)] = expr.IntegerValue(int64(nodeID))
	*out = newRow
	return true, nil
}

// mergeProps merges static (literal) props with dynamic (expression) props
// evaluated against row. Dynamic entries override same-keyed literals, allowing
// a mixed map like {name: "Alice", age: x} to set the literal "name" and the
// runtime-evaluated "age". When fn is nil or produces no entries, static is
// returned unchanged (no allocation).
func mergeProps(static []propLiteral, fn PropsEvalFn, row Row) ([]propLiteral, error) {
	if fn == nil {
		return static, nil
	}
	dynEntries, err := fn(row)
	if err != nil {
		return nil, err
	}
	if len(dynEntries) == 0 {
		return static, nil
	}
	merged := make([]propLiteral, 0, len(static)+len(dynEntries))
	dynKeys := make(map[string]struct{}, len(dynEntries))
	for _, dp := range dynEntries {
		dynKeys[dp.Key] = struct{}{}
	}
	for _, sp := range static {
		if _, overridden := dynKeys[sp.key]; !overridden {
			merged = append(merged, sp)
		}
	}
	for _, dp := range dynEntries {
		merged = append(merged, propLiteral{key: dp.Key, value: dp.Value})
	}
	return merged, nil
}

// freshNodeKey returns a "__cx_<hex>" key that op.mutator's graph does not
// hold (see [mintNodeKey]). The key is never visible to Cypher callers; only
// the NodeID is emitted into the row.
func (op *CreateNode) freshNodeKey() string {
	return mintNodeKey(op.mutator, "")
}

// maxMintStep caps the stride [mintNodeKey] grows to while skipping keys the
// graph already holds.
const maxMintStep = 1 << 20

// SynthKeyMinter is an optional capability of a [GraphMutator] that hands out
// synthetic-key values from a block its writer owns (sprint 382 decision
// D599): concurrent writers then mint keys in disjoint ranges, which a
// B+tree keyed by the key bytes places in different leaves. The values are
// drawn from the mutator's [lpg.KeySequence], so they are distinct from every
// other value the sequence hands out. ok is false when no value can be given
// (the transaction cannot write); the caller then draws from the sequence.
type SynthKeyMinter interface {
	NextSynthKeyValue() (v uint64, ok bool)
}

// mintNodeKey returns synthKeyPrefix + infix + hex(n) for a value n drawn from
// the target graph's [lpg.KeySequence] such that the key is not interned in m's
// graph, live or tombstoned (rmp #3015).
//
// The sequence belongs to the graph, not to the process, so two graphs in one
// process mint the same keys for the same history: a simulator that replays one
// seed twice in a process sees identical keys, hence identical mapper shards and
// identical WAL id reservations (WAL v2 step 4). Every engine writing one graph
// shares its sequence, so concurrent statements never draw the same value.
//
// The sequence alone keeps keys distinct only among the keys minted from it. A
// graph may also hold synthetic keys it did not mint since it was loaded — keys
// recovered from disk past the seed scan, or written through the lpg API — and
// interning one of those returns the existing node, so a CREATE would silently
// take over a committed node. mintNodeKey therefore asks the graph, through
// [GraphMutator.ResolveNodeID] (one read-locked shard lookup, no allocation),
// whether the candidate is taken. On a hit the stride doubles, so a run of k
// occupied keys is crossed in O(log k) probes rather than k, and every candidate
// is still a distinct sequence value: two concurrent statements can never be
// handed the same key.
//
// The guarantee is against keys interned before the probe. A key from outside
// the sequence interned between the probe and the caller's AddNode — a caller of
// the lpg API writing a "__cx_" key concurrently — is not excluded; no generated
// key can race another generated key.
//
// A nil m (unit tests that build an operator without a mutator) mints from a
// fresh sequence with no probe.
func mintNodeKey(m GraphMutator, infix string) string {
	if m == nil {
		var local lpg.KeySequence
		return synthKeyPrefix + infix + strconv.FormatUint(local.Add(1), 16)
	}
	seq := m.KeySequence()
	bm, _ := m.(SynthKeyMinter)
	step := uint64(1)
	for {
		// The first candidate comes from the writer's own block when the
		// mutator has one (D599); a probe hit strides through the shared
		// sequence, whose values are distinct from every block's.
		var v uint64
		var ok bool
		if bm != nil && step == 1 {
			v, ok = bm.NextSynthKeyValue()
		}
		if !ok {
			v = seq.Add(step)
		}
		key := synthKeyPrefix + infix + strconv.FormatUint(v, 16)
		if _, taken := m.ResolveNodeID(key); !taken {
			return key
		}
		if step < maxMintStep {
			step <<= 1
		}
	}
}

// seedNodeKeySequence starts m's graph's key sequence past the largest
// __cx_<hex> suffix the graph holds, the first time any CreateNode, Merge or
// MergePattern operator over that graph is initialised ([lpg.KeySequence.SeedOnce]).
// Minting for a recovered graph then rarely probes an occupied key; uniqueness
// does not rest on the seed but on [mintNodeKey]'s probe.
//
// Cost is O(N) over the distinct keys in the graph, once per graph. A nil
// mutator is a no-op, so the operators stay usable in unit tests built without
// a mutator.
func seedNodeKeySequence(m GraphMutator) {
	if m == nil {
		return
	}
	m.KeySequence().SeedOnce(func() uint64 { return maxSynthKeySuffix(m) })
}

// maxSynthKeySuffix returns the largest synthetic-key suffix interned in m's
// graph, 0 when there is none.
func maxSynthKeySuffix(m GraphMutator) uint64 {
	var maxSeen uint64
	m.WalkNodeIDs(func(id graph.NodeID) bool {
		key, ok := m.ResolveNodeLabel(id)
		if !ok {
			return true
		}
		if v, ok := parseSynthKeySuffix(key); ok && v > maxSeen {
			maxSeen = v
		}
		return true
	})
	return maxSeen
}

// parseSynthKeySuffix returns the numeric hex suffix of a synthetic node key
// minted by either [CreateNode.freshNodeKey] (form "__cx_<hex>") or
// [Merge.freshNodeKey] (form "__cx_merge_<hex>"). It returns (0, false) when
// key does not match either synthetic-key pattern, when the suffix is empty,
// or when the suffix is not a valid hexadecimal uint64.
//
// Both operators draw from the graph's [lpg.KeySequence], so the seeding scan
// must advance the sequence past the maximum value found across BOTH key
// forms. Recognising the "__cx_merge_<hex>" form is what stops a
// one-process-per-command consumer from re-minting __cx_merge_1 on every
// MERGE and silently collapsing distinct nodes across a store reopen.
func parseSynthKeySuffix(key string) (uint64, bool) {
	suffix, ok := strings.CutPrefix(key, synthKeyPrefix)
	if !ok {
		return 0, false
	}
	// Merge-created keys carry an extra "merge_" segment before the hex.
	if rest, isMerge := strings.CutPrefix(suffix, mergeKeyInfix); isMerge {
		suffix = rest
	}
	if suffix == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(suffix, 16, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// Close closes the child operator.
func (op *CreateNode) Close() error {
	return op.child.Close()
}

// ─────────────────────────────────────────────────────────────────────────────
// parsePropLiteral — minimal literal-map parser
// ─────────────────────────────────────────────────────────────────────────────

// parsePropLiteral parses a Cypher literal property-map TEXT of the form
// `{key: value, ...}` into a slice of propLiteral. Its only caller is the
// whole-entity text mode of [NewSetProperty]; the CREATE, MERGE and SET-map
// operators receive the parsed map instead (see prop_map.go, rmp #3180).
// Non-literal and $param values are skipped, a null value is omitted, and a
// nested collection or a list with a null element is a hard
// InvalidPropertyType error. Returns nil (no error) for an empty or absent
// map, or a bare $param.
func parsePropLiteral(s string) ([]propLiteral, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "$") {
		// A whole property map supplied as a bare parameter — CREATE (n $props).
		// The binding is not available at plan construction; defer it (return no
		// entries) so WithParams resolves it via parseWholeMapParam once params
		// are supplied (#2028), rather than failing the build.
		return nil, nil
	}
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return nil, fmt.Errorf("expected map literal enclosed in {}, got %q", s)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return nil, nil
	}

	var out []propLiteral
	parts := splitMapItems(inner)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		colonIdx := strings.Index(part, ":")
		if colonIdx < 0 {
			return nil, fmt.Errorf("missing ':' in map item %q", part)
		}
		key := strings.TrimSpace(part[:colonIdx])
		// key is already the decoded name: the map string is MapLiteral.String(),
		// whose keys the parser unescaped once (unescapeSymbolicName). Stripping
		// backticks again removed ones that belong to the name (rmp #3179).
		valStr := strings.TrimSpace(part[colonIdx+1:])

		if strings.HasPrefix(valStr, "$") {
			// $param reference — deferred; skip for now.
			continue
		}
		pv, err := parsePropValue(valStr)
		if err != nil {
			if errors.Is(err, ErrPropertyValueIsNull) {
				continue // null value: openCypher says do not set the property
			}
			if isInvalidPropertyValueErr(err) {
				// A nested collection, or a list with a null element, is a hard
				// InvalidPropertyType error, not a deferrable non-literal:
				// fail-stop rather than store or drop it (F3, rmp #2941).
				return nil, err
			}
			// Non-literal expression (variable ref, property access, arithmetic):
			// silently defer. The physical builder is responsible for installing a
			// PropsEvalFn that evaluates these at runtime.
			continue // intentional: non-literal values are deferred, not an error
		}
		out = append(out, propLiteral{key: key, value: pv})
	}
	return out, nil
}

// quoteEscaped reports whether the quote byte at index i in s is escaped —
// that is, preceded by an ODD number of consecutive backslashes. An even count
// (including zero) means the backslashes are themselves escaped (\\) and the
// quote is a real string delimiter. A naive s[i-1]=='\\' test misfires on even
// backslash runs (e.g. the closing quote of the printed form of a value ending
// in one backslash, "'x\\'"), fusing the quote with the value and corrupting
// or dropping sibling properties.
func quoteEscaped(s string, i int) bool {
	bs := 0
	for k := i - 1; k >= 0 && s[k] == '\\'; k-- {
		bs++
	}
	return bs%2 == 1
}

// splitMapItems splits a comma-separated list of map items (or list
// elements) at its TOP-LEVEL commas: a comma inside a string literal, a nested
// map or list, or a parenthesised group is part of the item. The parentheses
// matter because any expression may be a map value, and a function call or a
// reduce() carries its own commas — `{blob: reduce(s = 'z', i IN range(1, 16) |
// s + s)}` and `{x: substring('abc', 0, 1)}` were split inside the call, and the
// fragment after the comma failed with "missing ':' in map item" (rmp #2975).
func splitMapItems(s string) []string {
	var parts []string
	depth := 0
	inStr := false
	strChar := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == strChar && !quoteEscaped(s, i) {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = true
			strChar = c
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		parts = append(parts, s[start:])
	}
	return parts
}

// parseWholeMapParam expands a bare `$name` whole property-map parameter into
// property entries for the CREATE property-map paths (#2028). Semantics mirror
// a `{…}` literal map on CREATE:
//   - a non-map, non-null parameter is a TypeError (a scalar/list cannot be a
//     whole property map);
//   - a null parameter yields no properties;
//   - a null-valued map entry is omitted (assigning null on CREATE is a no-op);
//   - a map- or nested-collection-valued entry is InvalidPropertyType.
//
// An unbound parameter is an error.
func parseWholeMapParam(s string, params map[string]expr.Value) ([]propLiteral, error) {
	name := strings.TrimPrefix(s, "$")
	v, ok := params[name]
	if !ok {
		return nil, fmt.Errorf("unbound parameter $%s", name)
	}
	if v == nil || expr.IsNull(v) {
		// A null whole-property-map parameter is treated leniently: it yields no
		// properties, so CREATE (n:L $m) with $m=null creates an empty labelled
		// node rather than raising an error. This mirrors the null-literal-map
		// no-op and GoGraph's uniform "assigning null is a no-op" rule (see the
		// per-entry handling below). It is a deliberate, documented divergence
		// from Neo4j, which raises a TypeError for a null whole-map parameter;
		// kept intentionally (rmp #2036, user decision 2026-07-17) because it is
		// internally consistent, TCK-neutral, and changing it would break callers
		// relying on the lenient behaviour. Do not "fix" this to error without
		// re-confirming the decision.
		return nil, nil
	}
	mv, isMap := v.(expr.MapValue)
	if !isMap {
		return nil, &expr.EvalError{Msg: fmt.Sprintf("TypeError: property map parameter $%s: expected a Map but was %s", name, v.Kind())}
	}
	// null-valued entries are reported separately by exprMapValueToEntries; on
	// CREATE they are simply omitted (a null property assignment is a no-op).
	props, _, err := exprMapValueToEntries("$"+name, mv)
	return props, err
}

// parsePropValueWithParams parses a single Cypher literal value string into a
// lpg.PropertyValue, substituting parameter references of the form "$name"
// from the supplied params map.
//
// When params is nil (or empty) the function behaves identically to
// parsePropValue.
func parsePropValueWithParams(s string, params map[string]expr.Value) (lpg.PropertyValue, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "$") {
		return resolveParamPropValue(strings.TrimPrefix(s, "$"), params)
	}
	return parsePropValue(s)
}

// resolveParamPropValue resolves the property value of the query parameter
// $name. An unbound name is an error, which the property-map resolvers treat
// as a deferred value.
func resolveParamPropValue(name string, params map[string]expr.Value) (lpg.PropertyValue, error) {
	v, ok := params[name]
	if !ok {
		return lpg.PropertyValue{}, fmt.Errorf("unbound parameter $%s", name)
	}
	// A parameter resolving to null: on CREATE assigning null is a no-op (the
	// caller omits the key on ErrPropertyValueIsNull); on MERGE the caller
	// raises MergeReadOwnWrites. Return the typed sentinel so both contexts
	// are distinguished uniformly with the literal-null path.
	if v == nil || expr.IsNull(v) {
		return lpg.PropertyValue{}, ErrPropertyValueIsNull
	}
	// The shared converter stores a temporal value and refuses every kind
	// that is not a property, so the literal builders fail-stop instead of
	// deferring the key to an evaluator that may drop it (rmp #2958).
	return exprValueToProperty(v)
}

// parsePropValue parses a single Cypher literal value string into a
// lpg.PropertyValue.
//
// In addition to the primitive literals (string, boolean, integer, float) the
// parser recognises temporal function calls expressed as their source-text
// representation and list literals:
//
//	date('YYYY-MM-DD')                       → encoded PropString with magic prefix
//	localdatetime('YYYY-MM-DDTHH:MM:SS')     → encoded PropString
//	datetime('YYYY-MM-DDTHH:MM:SS±HH:MM')    → encoded PropString
//	localtime('HH:MM:SS')                    → encoded PropString
//	time('HH:MM:SS±HH:MM')                   → encoded PropString
//	duration('P...')                         → encoded PropString
//	[v1, v2, ...]                            → lpg.PropList (elements parsed recursively)
//
// Temporal values are persisted as [lpg.PropString] with a leading
// SOH-byte tag (0x01..0x06) followed by the canonical openCypher textual
// form. This keeps the WAL backward-compatible (existing PropString payloads
// do not start with a SOH byte) while allowing temporal values to round-trip
// snapshot+WAL replay without introducing a new property kind.
func parsePropValue(s string) (lpg.PropertyValue, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return lpg.PropertyValue{}, fmt.Errorf("empty value")
	}
	// NULL literal — by openCypher semantics, setting a property to null
	// removes (or never sets) the property. The caller is expected to
	// consult ErrPropertyValueIsNull and skip the SetNodeProperty /
	// SetEdgeProperty call entirely. Returning a typed sentinel rather
	// than the zero PropertyValue lets the caller distinguish "skip"
	// from "encoding error".
	if s == "null" {
		return lpg.PropertyValue{}, ErrPropertyValueIsNull
	}
	// List literal: [v1, v2, ...].
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		return parsePropList(s[1 : len(s)-1])
	}
	// Map literal: {k: v, ...}. A map is not a valid property value
	// (openCypher InvalidPropertyType). Reject with the nested-value sentinel
	// so the literal builders fail-stop rather than defer-and-drop it (F3). A
	// leading '{' can only be a bare map here — a quoted string starts with '"'
	// or '\'', and a temporal constructor with a map argument (datetime({...}))
	// starts with its function name, so neither reaches this branch.
	if s[0] == '{' {
		return lpg.PropertyValue{}, ErrNestedPropertyValue
	}
	return parsePropScalar(s)
}

// parsePropScalar parses a non-list, non-null Cypher scalar literal value
// (temporal function call, string, boolean, float, or integer). It is
// extracted from [parsePropValue] to keep cyclomatic complexity manageable.
func parsePropScalar(s string) (lpg.PropertyValue, error) {
	// Temporal function calls (string-form constructors).
	if pv, ok, err := parseTemporalLiteral(s); ok {
		return pv, err
	}
	// String literal.
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') {
		end := s[0]
		if s[len(s)-1] != end {
			return lpg.PropertyValue{}, fmt.Errorf("unterminated string literal %q", s)
		}
		return lpg.StringValue(unescapeString(s[1 : len(s)-1])), nil
	}
	// Boolean.
	if s == "true" {
		return lpg.BoolValue(true), nil
	}
	if s == "false" {
		return lpg.BoolValue(false), nil
	}
	// Float (contains dot).
	if strings.Contains(s, ".") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("invalid float %q: %w", s, err)
		}
		return lpg.Float64Value(f), nil
	}
	// Integer (decimal, may be negative).
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return lpg.PropertyValue{}, fmt.Errorf("invalid literal %q: %w", s, err)
	}
	return lpg.Int64Value(i), nil
}

// parsePropList parses the inner content of a Cypher list literal (the part
// between [ and ]). It splits elements using [splitMapItems] (which respects
// string and nested-bracket boundaries) and recursively calls [parsePropValue]
// on each element.
//
// An empty list literal "[]" produces a zero-element PropList. A null element
// refuses the whole list with [ErrNullListElement] (rmp #2941): a stored list
// cannot contain null, and dropping the element stored a different value from
// the one the statement wrote.
func parsePropList(inner string) (lpg.PropertyValue, error) {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return lpg.ListValue(nil), nil
	}
	parts := splitMapItems(inner)
	elems := make([]lpg.PropertyValue, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		// A nested list or map element makes the whole value an invalid
		// property (openCypher InvalidPropertyType). Reject before recursing
		// so it is never stored (F3).
		if part != "" && (part[0] == '[' || part[0] == '{') {
			return lpg.PropertyValue{}, ErrNestedPropertyValue
		}
		pv, err := parsePropValue(part)
		if err != nil {
			if errors.Is(err, ErrPropertyValueIsNull) {
				return lpg.PropertyValue{}, ErrNullListElement
			}
			return lpg.PropertyValue{}, fmt.Errorf("list element %q: %w", part, err)
		}
		elems = append(elems, pv)
	}
	return lpg.ListValue(elems), nil
}

// exprListToLPGList converts an [expr.ListValue] (a query parameter or
// intermediate expression value) to an [lpg.PropList] property value. Each
// element is converted by [exprScalarToProperty]; a null element, a nested
// collection or any other unstorable element refuses the whole list with its
// InvalidPropertyType sentinel.
func exprListToLPGList(lv expr.ListValue) (lpg.PropertyValue, error) {
	elems := make([]lpg.PropertyValue, 0, len(lv))
	for _, v := range lv {
		if v == nil || expr.IsNull(v) {
			// A stored list cannot contain null (rmp #2941).
			return lpg.PropertyValue{}, ErrNullListElement
		}
		pv, err := exprScalarToProperty(v)
		if err != nil {
			return lpg.PropertyValue{}, err
		}
		elems = append(elems, pv)
	}
	return lpg.ListValue(elems), nil
}

// unescapeString reverses the escaping applied by the AST printer
// ([ast.StringLiteral.String]) when the IR stringify -> reparse round trip
// reads a string value back. It scans the input ONCE, left to right, consuming
// each backslash escape as a single unit. A single pass is required for
// correctness: the previous sequential strings.ReplaceAll implementation
// mangled backslash runs — e.g. a literal backslash-n (the two characters
// "\\n") printed as "\\\\n" was decoded first to "\\n" and then to a newline,
// silently corrupting the value. Recognised escapes mirror the printer and the
// common Cypher set (\" \' \\ \n \t); an unrecognised backslash sequence is
// passed through verbatim.
func unescapeString(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case '"':
			b.WriteByte('"')
		case '\'':
			b.WriteByte('\'')
		case '\\':
			b.WriteByte('\\')
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		default:
			// Unrecognised escape: keep the backslash and the following byte.
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
