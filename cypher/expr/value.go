// Package expr defines the runtime value model for the Cypher executor.
//
// # Value model
//
// A [Value] is a typed, immutable datum produced or consumed by an executor
// operator. Every value carries a [Kind] tag used by the planner and executor
// to dispatch without interface boxing in hot paths.
//
// # Three-valued logic (3VL)
//
// NULL is a first-class singleton ([Null]). Comparisons involving NULL return
// NULL, not false, in accordance with openCypher 9 §4.1.3. Callers that need
// boolean truth must use [IsTruthy].
//
// # Ordering
//
// [Compare] implements the orderability of CIP2016-06-14 for use in ORDER BY,
// min, and max. Across different types the ascending global sort order is:
//
//	Map < Node < Relationship < List < Path < DateTime < LocalDateTime <
//	Date < Time < LocalTime < Duration < String < Boolean < Number < NULL
//
// Integer and Float are one type, Number, ordered by magnitude with NaN the
// largest number. NULL sorts after every other value. Within any other type,
// Compare applies that type's own ordering.
//
// # Concurrency
//
// All Value implementations are immutable after construction. Concurrent reads
// are safe without external locking.
package expr

import (
	"fmt"
	"maps"
	"math"
	"slices"
)

// ─────────────────────────────────────────────────────────────────────────────
// Kind
// ─────────────────────────────────────────────────────────────────────────────

// Kind identifies the concrete type of a [Value].
type Kind uint8

const (
	// KindNull is the NULL kind.
	KindNull Kind = iota
	// KindInteger is the 64-bit signed integer kind.
	KindInteger
	// KindFloat is the 64-bit IEEE-754 float kind.
	KindFloat
	// KindString is the UTF-8 string kind.
	KindString
	// KindBool is the boolean kind.
	KindBool
	// KindList is the ordered list kind.
	KindList
	// KindMap is the property map kind.
	KindMap
	// KindNode is the graph node kind.
	KindNode
	// KindRelationship is the graph relationship kind.
	KindRelationship
	// KindPath is the graph path kind.
	KindPath
)

// String returns a human-readable label for the kind.
func (k Kind) String() string {
	switch k {
	case KindNull:
		return "Null"
	case KindInteger:
		return "Integer"
	case KindFloat:
		return "Float"
	case KindString:
		return "String"
	case KindBool:
		return "Bool"
	case KindList:
		return "List"
	case KindMap:
		return "Map"
	case KindNode:
		return "Node"
	case KindRelationship:
		return "Relationship"
	case KindPath:
		return "Path"
	case KindDate, KindLocalDateTime, KindDateTime, KindLocalTime, KindTime, KindDuration:
		return temporalKindLabel(k)
	case KindPoint:
		return "Point"
	default:
		return fmt.Sprintf("Kind(%d)", uint8(k))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Value interface
// ─────────────────────────────────────────────────────────────────────────────

// Value is a typed, immutable Cypher runtime datum. Implementations must be
// comparable by [Equal] and hashable by [Hash]. All implementations in this
// package are safe for concurrent reads without external locking.
type Value interface {
	// Kind returns the kind tag of this value.
	Kind() Kind

	// Equal returns the three-valued equality result: Null if either operand is
	// Null, BoolValue(true/false) otherwise. Callers must never compare Value
	// using Go == ; use Equal and then [IsTruthy].
	Equal(other Value) Value

	// Hash returns a hash suitable for use as a map key. Two values that are
	// equal (per openCypher semantics, i.e., IsTruthy(a.Equal(b))) must have
	// the same hash. NULL has a defined hash (0) but must never be used as a
	// map key in practice.
	Hash() uint64

	// String returns a human-readable representation of the value.
	String() string
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// IsTruthy returns true iff v is BoolValue(true). NULL and false both return
// false, matching Cypher predicate semantics.
func IsTruthy(v Value) bool {
	b, ok := v.(BoolValue)
	return ok && bool(b)
}

// Holds reports whether the predicate whose value is v holds: true does, false and null
// do not. Any other value is an error, as it is for AND, OR and NOT: `WHERE n.name` over
// a string kept no row and said nothing (rmp #4110).
func Holds(v Value) (bool, error) {
	if b, ok := v.(BoolValue); ok {
		return bool(b), nil
	}
	return false, notPredicateError(v)
}

// notPredicateError is the error of [Holds] over v, which is no Boolean: nil for null.
func notPredicateError(v Value) error {
	if v == nil || IsNull(v) {
		return nil
	}
	return &EvalError{Msg: fmt.Sprintf("InvalidArgumentType: a predicate must be a Boolean, got %s", v.Kind())}
}

// IsNull reports whether v is the NULL singleton.
func IsNull(v Value) bool { return v.Kind() == KindNull }

// ─────────────────────────────────────────────────────────────────────────────
// nullValue
// ─────────────────────────────────────────────────────────────────────────────

// nullValue is the concrete type of the NULL singleton. It is unexported;
// callers use the [Null] variable.
type nullValue struct{}

// Null is the NULL singleton. Comparisons against NULL always return Null.
//
// The package-level singleton is the intended design (3VL null).
var Null Value = nullValue{}

func (nullValue) Kind() Kind     { return KindNull }
func (nullValue) Hash() uint64   { return 0 }
func (nullValue) String() string { return "null" }

// Equal always returns Null per three-valued logic: NULL compared to anything
// is NULL.
func (nullValue) Equal(_ Value) Value { return Null }

// ─────────────────────────────────────────────────────────────────────────────
// IntegerValue
// ─────────────────────────────────────────────────────────────────────────────

// IntegerValue is a 64-bit signed integer Cypher value.
type IntegerValue int64

// Kind implements [Value].
func (v IntegerValue) Kind() Kind { return KindInteger }

// Hash implements [Value]. This folds the raw int64 bits and is unrelated to
// [FloatValue.Hash]'s IEEE-754 bit pattern, so a numerically-equal Integer and
// Float (1 and 1.0, equal per [IntegerValue.Equal]) hash differently here.
// DISTINCT/grouping/UNION need cross-type consistency and must use
// [EquivalentHash] instead, never this method directly.
func (v IntegerValue) Hash() uint64 {
	return uint64(v) ^ (uint64(v) >> 32)
}

// String returns the decimal representation of the integer.
func (v IntegerValue) String() string { return fmt.Sprintf("%d", int64(v)) }

// Equal returns Null if other is Null, BoolValue(true) when both sides
// hold the same numeric value, BoolValue(false) otherwise. A cross-type
// Int/Float comparison is EXACT per CIP2016-06-14 (unlimited-precision
// numeric equality via [intEqualsFloat]): 1 == 1.0 and 2^53 == 2^53.0 are
// true, but a large integer that no float64 can represent — e.g. 2^53+1 —
// is NOT equal to the nearest float (2^53.0), and no float with a fractional
// part, NaN or ±Inf equals any integer.
func (v IntegerValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case IntegerValue:
		return BoolValue(v == o)
	case FloatValue:
		return BoolValue(intEqualsFloat(int64(v), float64(o)))
	}
	return BoolValue(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// FloatValue
// ─────────────────────────────────────────────────────────────────────────────

// FloatValue is a 64-bit IEEE-754 floating-point Cypher value.
type FloatValue float64

// Kind implements [Value].
func (v FloatValue) Kind() Kind { return KindFloat }

// Hash implements [Value].
func (v FloatValue) Hash() uint64 {
	bits := math.Float64bits(float64(v))
	return bits ^ (bits >> 32)
}

// String returns the decimal representation of the float.
func (v FloatValue) String() string { return fmt.Sprintf("%g", float64(v)) }

// Equal returns Null if other is Null, BoolValue per IEEE-754 equality
// otherwise (NaN != NaN). A cross-type Float/Int comparison is EXACT per
// CIP2016-06-14 (unlimited-precision numeric equality via [intEqualsFloat]):
// 1.0 == 1 and 2^53.0 == 2^53 are true, but float 2^53.0 does NOT equal the
// distinct integer 2^53+1 (which no float64 can represent), and a float with
// a fractional part, NaN or ±Inf never equals any integer.
func (v FloatValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case FloatValue:
		return BoolValue(float64(v) == float64(o))
	case IntegerValue:
		return BoolValue(intEqualsFloat(int64(o), float64(v)))
	}
	return BoolValue(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// StringValue
// ─────────────────────────────────────────────────────────────────────────────

// StringValue is a UTF-8 string Cypher value.
type StringValue string

// Kind implements [Value].
func (v StringValue) Kind() Kind { return KindString }

// String returns the value enclosed in double quotes.
func (v StringValue) String() string { return fmt.Sprintf("%q", string(v)) }

// Hash implements [Value] using FNV-1a for zero-alloc performance.
func (v StringValue) Hash() uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for i := 0; i < len(v); i++ {
		h ^= uint64(v[i])
		h *= prime64
	}
	return h
}

// Equal returns Null if other is Null, BoolValue per string equality otherwise.
func (v StringValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(StringValue)
	return BoolValue(ok && v == o)
}

// ─────────────────────────────────────────────────────────────────────────────
// BoolValue
// ─────────────────────────────────────────────────────────────────────────────

// BoolValue is a Cypher boolean value (true or false). Note that Cypher's
// three-valued logic introduces a third truth state, NULL, which is not
// representable as BoolValue; use [Null] for that.
type BoolValue bool

// Kind implements [Value].
func (v BoolValue) Kind() Kind { return KindBool }

// String returns "true" or "false".
func (v BoolValue) String() string {
	if bool(v) {
		return "true"
	}
	return "false"
}

// Hash implements [Value].
func (v BoolValue) Hash() uint64 {
	if bool(v) {
		return 1
	}
	return 0
}

// Equal returns Null if other is Null, BoolValue per boolean equality otherwise.
func (v BoolValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(BoolValue)
	return BoolValue(ok && v == o)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListValue
// ─────────────────────────────────────────────────────────────────────────────

// ListValue is an ordered list of Cypher values.
type ListValue []Value

// Kind implements [Value].
func (v ListValue) Kind() Kind { return KindList }

// String returns the Cypher list literal representation.
func (v ListValue) String() string {
	if len(v) == 0 {
		return "[]"
	}
	b := make([]byte, 0, 2+len(v)*8)
	b = append(b, '[')
	for i, elem := range v {
		if i > 0 {
			b = append(b, ',', ' ')
		}
		b = append(b, elem.String()...)
	}
	b = append(b, ']')
	return string(b)
}

// Hash combines element hashes using a polynomial rolling hash.
func (v ListValue) Hash() uint64 {
	h := uint64(14695981039346656037)
	for _, elem := range v {
		h = h*1099511628211 ^ elem.Hash()
	}
	return h
}

// Equal returns Null if either operand is Null or contains Null. Returns
// BoolValue(false) if lengths differ. Otherwise returns Null if any element
// comparison yields Null, else BoolValue(all elements equal).
func (v ListValue) Equal(other Value) Value { return equalLists(nil, v, other) }

func equalLists(w *Work, v ListValue, other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(ListValue)
	if !ok || len(v) != len(o) {
		return BoolValue(false)
	}
	// Three-valued list equality per openCypher: a single FALSE element
	// comparison short-circuits to FALSE (overrides any prior NULLs); a
	// pure mix of TRUEs and NULLs yields NULL; all-TRUE yields TRUE.
	sawNull := false
	for i := range v {
		if w.Stopped(1) {
			return Null
		}
		r := equalValues(w, v[i], o[i])
		if IsNull(r) {
			sawNull = true
			continue
		}
		if !IsTruthy(r) {
			return BoolValue(false)
		}
	}
	if sawNull {
		return Null
	}
	return BoolValue(true)
}

// ─────────────────────────────────────────────────────────────────────────────
// MapValue
// ─────────────────────────────────────────────────────────────────────────────

// MapValue is a property map from string keys to Cypher values.
type MapValue map[string]Value

// Kind implements [Value].
func (v MapValue) Kind() Kind { return KindMap }

// String returns the Cypher map literal representation, keys in ascending byte
// order.
func (v MapValue) String() string {
	if len(v) == 0 {
		return "{}"
	}
	b := make([]byte, 0, 2+len(v)*16)
	b = append(b, '{')
	for i, k := range slices.Sorted(maps.Keys(v)) {
		if i > 0 {
			b = append(b, ',', ' ')
		}
		b = append(b, k...)
		b = append(b, ':', ' ')
		b = append(b, v[k].String()...)
	}
	b = append(b, '}')
	return string(b)
}

// Hash combines key and value hashes using XOR so the result is
// order-independent (map semantics).
func (v MapValue) Hash() uint64 {
	var h uint64
	for k, val := range v {
		kh := StringValue(k).Hash()
		h ^= kh*1099511628211 ^ val.Hash()
	}
	return h
}

// Equal returns Null if either operand is Null. Returns BoolValue(false) if
// key sets differ. Otherwise returns Null if any value comparison yields Null,
// else BoolValue(all values equal).
func (v MapValue) Equal(other Value) Value { return equalMaps(nil, v, other) }

func equalMaps(w *Work, v MapValue, other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(MapValue)
	if !ok || len(v) != len(o) {
		return BoolValue(false)
	}
	// Three-valued map equality per openCypher, mirroring ListValue.Equal: a
	// single FALSE entry comparison short-circuits to FALSE (overrides any
	// prior NULLs); a pure mix of TRUEs and NULLs yields NULL; all-TRUE
	// yields TRUE. Go's map iteration order is randomized per run, so a
	// NULL-yielding entry must NOT short-circuit the whole comparison the
	// way the FALSE case does — doing so (as an earlier version of this
	// method did) made the overall result depend on which entry the
	// randomized iteration happened to visit first, silently returning a
	// different Value (Null vs. BoolValue(false)) for the identical pair of
	// maps across different calls.
	sawNull := false
	for k, val := range v {
		if w.Stopped(1) {
			return Null
		}
		oval, exists := o[k]
		if !exists {
			return BoolValue(false)
		}
		r := equalValues(w, val, oval)
		if IsNull(r) {
			sawNull = true
			continue
		}
		if !IsTruthy(r) {
			return BoolValue(false)
		}
	}
	if sawNull {
		return Null
	}
	return BoolValue(true)
}

// ─────────────────────────────────────────────────────────────────────────────
// NodeValue
// ─────────────────────────────────────────────────────────────────────────────

// NodeValue represents a graph node at runtime. ID is the storage-layer node
// identifier. Labels and Properties are the node's metadata as returned by the
// persistence layer.
//
// Like every [Value], a NodeValue is treated as immutable after construction:
// callers must not mutate its Labels slice or Properties map once it has been
// produced by an operator. Under that contract concurrent reads are safe
// without external locking.
type NodeValue struct {
	Properties MapValue
	Labels     []string
	ID         uint64
	// Deleted reports whether the entity has been removed by an earlier
	// DELETE / DETACH DELETE clause in the same statement. Property and
	// label accessors raise EntityNotFound: DeletedEntityAccess when
	// Deleted is true (openCypher 9 §3.5.8 Return2 [15]/[16]); identity
	// accessors (id, type) and the structural fields (ID, Type) stay
	// readable so `RETURN type(r)` after `DELETE r` still works.
	Deleted bool
	// partial reports that Properties holds only the properties one expression
	// reads. See partial.go.
	partial bool
}

// Kind implements [Value].
func (v NodeValue) Kind() Kind { return KindNode }

// Hash implements [Value]; identity is determined by ID.
func (v NodeValue) Hash() uint64 { return v.ID ^ (v.ID >> 32) }

// String returns a short diagnostic representation of the node.
func (v NodeValue) String() string {
	return fmt.Sprintf("(node#%d)", v.ID)
}

// Equal returns Null if other is Null, BoolValue(true) iff both refer to
// the same node (node identity per openCypher semantics), in its eager or lazy
// form. A node never equals an integer, its own id included: values of different
// types are not equal (CIP2016-06-14). The pipeline carries a node as its raw id
// ([IntegerValue]); a reader that compares it with another value materialises it
// first (rmp #3783).
func (v NodeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case NodeValue:
		return BoolValue(v.ID == o.ID)
	case *LazyNodeValue:
		return BoolValue(v.ID == o.id)
	}
	return BoolValue(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// LazyNodeValue
// ─────────────────────────────────────────────────────────────────────────────

// NodeResolver fetches individual node attributes from the backing graph on
// demand, so a [LazyNodeValue] can answer a scalar `n.prop` / `n:Label` access
// without materialising the node's whole property map or label slice. The
// implementation (in package cypher) reads each attribute under the graph's
// property/label shard read lock, observing the same consistent snapshot the
// eager materialiser would, and must alias no graph-internal mutable state in
// the returned [Value].
//
// A NodeResolver is consulted only for a node the query's static analysis has
// proven is dereferenced solely through scalar accessors (see the lazy
// fast-path gate in package cypher); whole-node uses (properties/keys/labels
// functions, identity equality, bare projection) take the eager path and never
// construct a LazyNodeValue.
//
// Concurrency: an implementation must be safe for concurrent use, since a
// single resolver instance is shared across every row of a query and the engine
// is safe for concurrent reads. The package-cypher implementation satisfies this
// by holding only an immutable graph reference and locking each attribute fetch
// under the relevant shard read lock.
type NodeResolver interface {
	// NodeProperty returns the value of key on the node, and false when the
	// node does not carry that property (a missing key reads as null per
	// openCypher three-valued logic — the caller maps !ok to Null).
	NodeProperty(id uint64, key string) (Value, bool)
	// HasNodeLabel reports whether the node carries the named label.
	HasNodeLabel(id uint64, label string) bool
}

// LazyNodeValue is an on-demand-resolving node value used exclusively on the
// engine's non-escaping evaluation fast path (a WHERE predicate or a scalar
// projection whose RowContext is built, evaluated once, and discarded inside
// one evaluation at the query's pinned snapshot). Instead of eagerly copying the node's
// properties into a [MapValue] and boxing a full [NodeValue] per row, it carries
// only the node ID plus a [NodeResolver] and reads each touched scalar
// (`n.prop`, `n["lit"]`, `n:Label`) directly from storage when the evaluator
// asks for it.
//
// Soundness: a LazyNodeValue is produced only for a variable the static
// analysis proved is used solely through scalar accessors, so it is observed
// only by [evalProperty], [evalLabelPredicate] and the literal-string subscript
// path — never by whole-node consumers (properties()/keys()/labels()/id()/
// identity equality), which force eager materialisation upstream. A node
// deleted earlier in the same statement is never represented as a bare NodeID
// in a row (the DELETE operator stamps it as a Deleted [NodeValue]), so a LazyNodeValue is never constructed for a
// deleted entity and the DeletedEntityAccess contract is preserved by
// construction.
//
// It is a pointer type so that storing it in a [RowContext] costs a single
// small allocation (the struct itself) rather than the NodeValue box plus a
// per-row property map.
//
// Concurrency and mutability: a freshly [NewLazyNodeValue]-constructed instance
// is immutable after construction and safe for concurrent reads (the resolver
// performs its own locking). The engine additionally REUSES a per-node-variable
// instance across the rows of one query on its pooled non-escaping evaluation
// path, calling [LazyNodeValue.Reset] to rebind it each row. A reused instance
// is therefore mutable and is NOT safe to publish or share across goroutines:
// it is owned exclusively by, and lives exactly as long as, the single
// goroutine-owned pooled RowContext it accompanies, and the static analysis
// (see the engine's analyseNodeScalarUse) guarantees it never escapes the row
// in which it is read. Callers outside that pooled lifecycle must treat
// instances as immutable and must not call [LazyNodeValue.Reset].
//
// Detached lazy nodes (rmp #3339): an instance built by
// [NewDetachedLazyNodeValue] has a resolver that also implements
// [NodeMaterializer]. The engine puts such instances in the lists collect(n)
// builds on a read-only statement at a pinned snapshot, where they may be
// observed by ANY consumer: scalar accessors read through the resolver, and
// every whole-node consumer first replaces the value by the node it stands for
// ([ResolveLazyNodes]). A detached instance is never reset, is immutable and is
// safe for concurrent reads; it is valid only while its statement's read view
// is, and the engine resolves every value that leaves the statement.
type LazyNodeValue struct {
	res NodeResolver
	id  uint64
}

// NewLazyNodeValue constructs a [LazyNodeValue] for node id backed by res.
func NewLazyNodeValue(id uint64, res NodeResolver) *LazyNodeValue {
	return &LazyNodeValue{id: id, res: res}
}

// Reset rebinds the receiver to node id backed by res, so a single instance can
// be reused across the rows of one query on the engine's pooled non-escaping
// evaluation path instead of allocating a fresh struct per row. It writes BOTH
// fields (a recycled instance may carry a stale resolver from a prior query
// that reused the same pooled RowContext, possibly against a different graph),
// so the caller must always supply the current id AND res. It must only be used
// on an instance owned by a single goroutine for the duration of one row's
// evaluation; see the mutability note on [LazyNodeValue].
func (v *LazyNodeValue) Reset(id uint64, res NodeResolver) {
	v.id = id
	v.res = res
}

// ID returns the node's storage-layer identifier.
func (v *LazyNodeValue) ID() uint64 { return v.id }

// Property resolves key on demand, returning Null for an absent key (openCypher
// missing-property-is-null). It is the lazy counterpart of indexing a
// [NodeValue.Properties] map.
func (v *LazyNodeValue) Property(key string) Value {
	if v.res == nil {
		return Null
	}
	if pv, ok := v.res.NodeProperty(v.id, key); ok {
		return pv
	}
	return Null
}

// HasLabel resolves a single-label membership test on demand. It is the lazy
// counterpart of scanning [NodeValue.Labels].
func (v *LazyNodeValue) HasLabel(label string) bool {
	if v.res == nil {
		return false
	}
	return v.res.HasNodeLabel(v.id, label)
}

// nodeLabelsResolver is the optional extension of a [NodeResolver] that tests a list of labels
// with one read of the node.
type nodeLabelsResolver interface {
	// HasNodeLabels reports whether the node carries every label of labels.
	HasNodeLabels(id uint64, labels []string) bool
}

// hasLabels reports whether the node carries every label of labels.
func (v *LazyNodeValue) hasLabels(labels []string) bool {
	if r, ok := v.res.(nodeLabelsResolver); ok && len(labels) > 1 {
		return r.HasNodeLabels(v.id, labels)
	}
	for _, l := range labels {
		if !v.HasLabel(l) {
			return false
		}
	}
	return true
}

// Kind implements [Value]; a lazy node is a node.
func (v *LazyNodeValue) Kind() Kind { return KindNode }

// Hash implements [Value]; identity is determined by ID, matching
// [NodeValue.Hash] so the two forms hash consistently.
func (v *LazyNodeValue) Hash() uint64 { return v.id ^ (v.id >> 32) }

// String returns the same diagnostic form as the eager [NodeValue].
func (v *LazyNodeValue) String() string { return fmt.Sprintf("(node#%d)", v.id) }

// NodeMaterializer is the optional extension of a [NodeResolver] that builds
// the whole node a [LazyNodeValue] stands for. A lazy node whose resolver
// implements it is DETACHED: it may be held inside a list value for the rest of
// the statement that built it, and every consumer that needs the whole node
// obtains it through [LazyNodeValue.Materialize] (see [ResolveLazyNodes]).
//
// The implementation (in package cypher) reads through the statement's pinned
// read view, so every materialisation of one id within the statement yields the
// same node. A detached lazy node must therefore be resolved before that view
// is released: the engine resolves every value that leaves the statement.
//
// Concurrency: an implementation must be safe for concurrent use.
type NodeMaterializer interface {
	// MaterializeNode returns the whole node id stands for, and false when id
	// names no node visible to the resolver.
	MaterializeNode(id uint64) (NodeValue, bool)
}

// DetachedNodeResolver is the resolver of a detached [LazyNodeValue]: it reads
// single attributes and builds the whole node.
type DetachedNodeResolver interface {
	NodeResolver
	NodeMaterializer
}

// NewDetachedLazyNodeValue constructs a detached [LazyNodeValue]: one whose
// resolver can build the whole node, so the value may be held inside a list
// for the rest of its statement. It is immutable after construction and never
// rebound ([LazyNodeValue.Reset] must not be called on it), so it is safe for
// concurrent reads.
func NewDetachedLazyNodeValue(id uint64, res DetachedNodeResolver) *LazyNodeValue {
	return &LazyNodeValue{id: id, res: res}
}

// Detached reports whether v's resolver can build the whole node, i.e. whether
// v was built by [NewDetachedLazyNodeValue] or an equivalent constructor.
func (v *LazyNodeValue) Detached() bool {
	_, ok := v.res.(NodeMaterializer)
	return ok
}

// Materialize returns the whole node v stands for and true when v is detached
// and its node is visible; otherwise the zero NodeValue and false.
func (v *LazyNodeValue) Materialize() (NodeValue, bool) {
	m, ok := v.res.(NodeMaterializer)
	if !ok {
		return NodeValue{}, false
	}
	return m.MaterializeNode(v.id)
}

// ResolveLazyNodes returns v with every detached [LazyNodeValue] it holds — v
// itself, or an element of a list or map at any depth — replaced by the whole
// node it stands for. It copies only the containers on the path to a replaced
// element and returns v itself, without allocating, when v holds none. A lazy
// node that is not detached (the engine's row-bound lazy nodes) is left as it
// is.
//
// It is the single materialisation step of the lazy node lists the engine
// builds for collect(n) (rmp #3339): every consumer that observes a whole node
// — a function argument, a result row, a procedure argument, an UNWIND element
// — passes the value through it, so each sees exactly the node it would have
// seen had the list been built whole.
func ResolveLazyNodes(v Value) Value {
	r, _ := resolveLazyNodes(nil, v)
	return r
}

// NodeBuilder is [ResolveLazyNodes] for a caller that bounds what is built. A list of lazy
// nodes is small whatever the nodes hold, and can stand for gigabytes: Hold is told each node
// or copy of a list or map (then node is nil), with the bytes behind its slot, as it is built.
// An error of Hold ends the work.
//
// NodeBuilder is NOT safe for concurrent use.
type NodeBuilder struct {
	Hold func(node Value, bytes int64) error
}

// Resolve returns [ResolveLazyNodes] of v, or the error of Hold.
func (b *NodeBuilder) Resolve(v Value) (Value, error) {
	st := evalCallState{nodes: b}
	r, _ := resolveLazyNodes(&st, v)
	if st.work.err != nil {
		return nil, st.work.err
	}
	return r, nil
}

// resolveLazyNodes is [ResolveLazyNodes], also reporting whether it replaced
// anything. It ends early when the context of st does or its statement may not have the
// nodes; the caller asks st.worker().Err(). st is no interface: it is on the stack of an
// evaluation, and would escape.
func resolveLazyNodes(st *evalCallState, v Value) (Value, bool) {
	switch t := v.(type) {
	case *LazyNodeValue:
		if st.worker().Stopped(0) {
			return v, false
		}
		if nv, built := t.Materialize(); built {
			r := Value(nv)
			st.holdLazy(r, nodeBehind(&nv, math.MaxInt64))
			return r, true
		}
	case ListValue:
		if st.worker().Stopped(len(t)) {
			return v, false
		}
		var out ListValue
		for i, e := range t {
			r, changed := resolveLazyNodes(st, e)
			if !changed {
				if out != nil {
					out[i] = e
				}
				continue
			}
			if out == nil {
				st.holdLazy(nil, listBytes(len(t)))
				out = make(ListValue, len(t))
				copy(out, t[:i])
			}
			out[i] = r
			if st.worker().Stopped(0) {
				return v, false
			}
		}
		if out != nil {
			return out, true
		}
	case MapValue:
		if st.worker().Stopped(len(t)) {
			return v, false
		}
		var out MapValue
		for k, e := range t {
			r, changed := resolveLazyNodes(st, e)
			if !changed {
				continue
			}
			if out == nil {
				st.holdLazy(nil, mapBytes(len(t)))
				out = make(MapValue, len(t))
				for k2, e2 := range t {
					out[k2] = e2
				}
			}
			out[k] = r
			if st.worker().Stopped(0) {
				return v, false
			}
		}
		if out != nil {
			return out, true
		}
	}
	return v, false
}

// LazyNodeID returns the id of a node value in any of its node forms: a
// [NodeValue] or a [*LazyNodeValue]. ok is false for every other value.
func LazyNodeID(v Value) (id uint64, ok bool) {
	switch t := v.(type) {
	case NodeValue:
		return t.ID, true
	case *LazyNodeValue:
		return t.id, true
	}
	return 0, false
}

// Equal compares on node identity, symmetric with [NodeValue.Equal], so a lazy
// node compares equal to the same node in eager form.
func (v *LazyNodeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case *LazyNodeValue:
		return BoolValue(v.id == o.id)
	case NodeValue:
		return BoolValue(v.id == o.ID)
	}
	return BoolValue(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// RelationshipValue
// ─────────────────────────────────────────────────────────────────────────────

// RelationshipValue represents a graph relationship at runtime. ID is the
// storage-layer edge identifier. StartID and EndID are the endpoint node IDs.
//
// Like every [Value], a RelationshipValue is treated as immutable after
// construction: callers must not mutate its Properties map once it has been
// produced by an operator. Under that contract concurrent reads are safe
// without external locking.
type RelationshipValue struct {
	Properties MapValue
	Type       string
	ID         uint64
	StartID    uint64
	EndID      uint64
	// Deleted — see [NodeValue.Deleted].
	Deleted bool
	// partial — see NodeValue.partial.
	partial bool
}

// ─────────────────────────────────────────────────────────────────────────────
// LazyRelationshipValue
// ─────────────────────────────────────────────────────────────────────────────

// RelSource identifies, to a [RelationshipResolver], the ONE stored
// relationship a [LazyRelationshipValue] reads its properties from. Its fields
// are storage coordinates that package expr treats as opaque: it copies them
// into the value and hands them back to the resolver unchanged, and never
// interprets them.
//
// StartKey and EndKey are the STORAGE endpoints of the relationship — the
// direction under which the engine's property stores are keyed, which for an
// undirected reverse hop is the inverse of the traversal order. Handle is the
// stable per-edge handle of the bound parallel instance, and ByHandle records
// which of the engine's two property stores its routing ladder selected for
// this instance: the per-instance by-handle store when true, the per-pair
// coalesced store when false. The two are mutually exclusive by construction —
// see the routing ladder in package cypher — so a resolver must never fall back
// from one to the other, or a parallel sibling's value could leak into the
// answer.
//
// A RelSource is immutable once constructed and safe for concurrent reads.
type RelSource struct {
	StartKey string
	EndKey   string
	Handle   uint64
	ByHandle bool
}

// RelationshipResolver fetches individual relationship properties from the
// backing graph on demand, so a [LazyRelationshipValue] can answer a scalar
// `r.prop` access without materialising the relationship's whole property map.
// The implementation (in package cypher) reads the one property through the
// same pinned read view, the same store, and the same storage-to-runtime value
// conversion the eager materialiser would use, and must alias no
// graph-internal mutable state in the returned [Value].
//
// A RelationshipResolver is consulted only for a relationship the query's
// static analysis has proven is dereferenced solely through scalar accessors
// (see the lazy fast-path gate in package cypher); whole-relationship uses
// (properties/keys/type/startNode/endNode functions, identity equality, bare
// projection) take the eager path and never construct a LazyRelationshipValue.
//
// Concurrency: an implementation must be safe for concurrent use, since a
// single resolver instance is shared across every row of a query and the engine
// is safe for concurrent reads. The package-cypher implementation satisfies
// this by holding only an immutable pinned read view and performing each fetch
// under that view's own per-store contract.
type RelationshipResolver interface {
	// RelProperty returns the value of key on the relationship src identifies,
	// and false when that relationship carries no such property (a missing key
	// reads as null per openCypher three-valued logic — the caller maps !ok to
	// Null).
	RelProperty(src RelSource, key string) (Value, bool)
}

// LazyRelationshipValue is an on-demand-resolving relationship value, the
// relationship counterpart of [LazyNodeValue] and used on exactly the same
// engine fast path: a WHERE predicate, a scalar projection, or an aggregation
// pre-projection whose RowContext is built, evaluated once, and discarded
// within one evaluation at the query's pinned snapshot. Instead of copying the
// relationship's properties into a [MapValue] and boxing a full
// [RelationshipValue] per row, it carries the identity fields the engine has
// already computed cheaply (ID, type) plus a [RelSource] and a
// [RelationshipResolver], and reads each touched property (`r.prop`,
// `r["lit"]`) directly from storage when the evaluator asks for it.
//
// Soundness: a LazyRelationshipValue is produced only for a variable the static
// analysis proved is used solely through scalar property accesses and type
// predicates, so it is observed only by [evalProperty], [evalLabelPredicate]
// and the literal-string subscript path — never by whole-relationship consumers
// (properties()/keys()/type()/id()/startNode()/endNode()/identity equality/bare
// projection), which force eager materialisation upstream. A relationship
// deleted earlier in the same statement is never represented as a bare edge id
// in a row (the DELETE operator stamps it as a Deleted [RelationshipValue],
// which the engine forwards before the
// lazy path is reached), so a LazyRelationshipValue is never constructed for a
// deleted entity and the DeletedEntityAccess contract is preserved by
// construction.
//
// It is a pointer type so that storing it in a [RowContext] costs a single
// small allocation (the struct itself) rather than the RelationshipValue box
// plus a per-row property map.
//
// Concurrency and mutability: an instance is IMMUTABLE after construction and
// safe for concurrent reads (the resolver performs its own synchronisation).
// Unlike [LazyNodeValue] it is never rebound and never drawn from a reusable
// arena, so it carries no single-goroutine ownership contract: the engine
// allocates a fresh one per row. That difference is measured rather than
// stylistic — see the note on the engine's buildRelationshipValueFromRow.
type LazyRelationshipValue struct {
	res     RelationshipResolver
	relType string
	src     RelSource
	id      uint64
}

// NewLazyRelationshipValue constructs a [LazyRelationshipValue] for the
// relationship id of type relType, whose properties are resolved from src
// through res.
//
// It carries no endpoint ids (rmp #2674): a lazy value is built only for a
// variable used solely through scalar property accesses and type predicates,
// so no consumer can ask for its endpoints.
func NewLazyRelationshipValue(id uint64, relType string, src RelSource, res RelationshipResolver) *LazyRelationshipValue {
	return &LazyRelationshipValue{res: res, relType: relType, src: src, id: id}
}

// ID returns the relationship's storage-layer identifier.
func (v *LazyRelationshipValue) ID() uint64 { return v.id }

// RelType returns the relationship's type, resolved eagerly by the engine
// exactly as [RelationshipValue.Type] is.
func (v *LazyRelationshipValue) RelType() string { return v.relType }

// Property resolves key on demand, returning Null for an absent key (openCypher
// missing-property-is-null). It is the lazy counterpart of indexing a
// [RelationshipValue.Properties] map.
func (v *LazyRelationshipValue) Property(key string) Value {
	if v.res == nil {
		return Null
	}
	if pv, ok := v.res.RelProperty(v.src, key); ok {
		return pv
	}
	return Null
}

// Kind implements [Value]; a lazy relationship is a relationship.
func (v *LazyRelationshipValue) Kind() Kind { return KindRelationship }

// Hash implements [Value]; identity is determined by ID, matching
// [RelationshipValue.Hash] so the two forms hash consistently.
func (v *LazyRelationshipValue) Hash() uint64 { return v.id ^ (v.id >> 32) }

// String returns the same diagnostic form as the eager [RelationshipValue].
func (v *LazyRelationshipValue) String() string {
	return fmt.Sprintf("-[rel#%d:%s]->", v.id, v.relType)
}

// Equal compares on relationship identity, symmetric with
// [RelationshipValue.Equal], so a lazy relationship compares equal to the same
// relationship in eager form.
func (v *LazyRelationshipValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case *LazyRelationshipValue:
		return BoolValue(v.id == o.id)
	case RelationshipValue:
		return BoolValue(v.id == o.ID)
	}
	return BoolValue(false)
}

// Kind implements [Value].
func (v RelationshipValue) Kind() Kind { return KindRelationship }

// Hash implements [Value]; identity is determined by ID.
func (v RelationshipValue) Hash() uint64 { return v.ID ^ (v.ID >> 32) }

// String returns a short diagnostic representation of the relationship.
func (v RelationshipValue) String() string {
	return fmt.Sprintf("-[rel#%d:%s]->", v.ID, v.Type)
}

// Equal returns Null if other is Null, BoolValue(true) iff both refer
// to the same relationship (relationship identity per openCypher
// semantics), in its eager or lazy form. Like a node ([NodeValue.Equal]), a
// relationship never equals an integer (rmp #3783).
func (v RelationshipValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	switch o := other.(type) {
	case RelationshipValue:
		return BoolValue(v.ID == o.ID)
	case *LazyRelationshipValue:
		return BoolValue(v.ID == o.id)
	}
	return BoolValue(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// PathValue
// ─────────────────────────────────────────────────────────────────────────────

// PathValue represents an alternating sequence of nodes and relationships.
// Nodes has length len(Relationships)+1. An empty path contains exactly one
// node and no relationships.
//
// Like every [Value], a PathValue is treated as immutable after construction:
// callers must not mutate its Nodes or Relationships slices once it has been
// produced by an operator. Under that contract concurrent reads are safe
// without external locking.
type PathValue struct {
	Nodes         []NodeValue
	Relationships []RelationshipValue
}

// Kind implements [Value].
func (v PathValue) Kind() Kind { return KindPath }

// String returns the openCypher diagnostic representation of the path,
// wrapped in `<…>` so a path is visibly distinct from a bare node or
// relationship value. A zero-relationship path of a single node renders
// as `<(node)>`, matching the TCK convention.
//
// Each relationship is rendered direction-aware against the path's
// traversal order: when the relationship's storage StartID matches the
// preceding node, the forward form `-[rel]->` is used; otherwise the
// reverse form `<-[rel]-` is used. The renderer compares against the
// rel's StartID rather than re-querying the graph so a relationship
// projected with explicit direction (e.g. by the named-path fast path)
// renders consistently.
func (v PathValue) String() string {
	if len(v.Nodes) == 0 {
		return "<empty-path>"
	}
	b := make([]byte, 0, (len(v.Nodes)+len(v.Relationships))*16)
	b = append(b, '<')
	b = append(b, v.Nodes[0].String()...)
	for i, rel := range v.Relationships {
		prev := v.Nodes[i].ID
		forward := rel.StartID == prev
		inner := relInnerString(rel)
		if forward {
			b = append(b, '-')
			b = append(b, inner...)
			b = append(b, '-', '>')
		} else {
			b = append(b, '<', '-')
			b = append(b, inner...)
			b = append(b, '-')
		}
		b = append(b, v.Nodes[i+1].String()...)
	}
	b = append(b, '>')
	return string(b)
}

// relInnerString returns the bracketed `[…]` body of a relationship's
// rendering: the rel id, type, and properties. PathValue.String uses
// this to wrap the body with direction-appropriate dashes (forward
// `-[…]->`, reverse `<-[…]-`).
//
// rel.String() returns the canonical forward form `-[…]->`, so we
// strip the leading `-` and trailing `->` to recover the `[…]` body.
func relInnerString(rel RelationshipValue) string {
	s := rel.String()
	if len(s) >= 4 && s[0] == '-' && s[1] == '[' && s[len(s)-3] == ']' && s[len(s)-2] == '-' && s[len(s)-1] == '>' {
		return s[1 : len(s)-2]
	}
	return s
}

// Hash combines the hashes of the constituent nodes and relationships.
func (v PathValue) Hash() uint64 {
	h := uint64(14695981039346656037)
	for _, n := range v.Nodes {
		h = h*1099511628211 ^ n.Hash()
	}
	for _, r := range v.Relationships {
		h = h*1099511628211 ^ r.Hash()
	}
	return h
}

// Equal returns Null if other is Null. Two paths are equal iff they have the
// same sequence of node and relationship identities.
func (v PathValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(PathValue)
	if !ok || len(v.Nodes) != len(o.Nodes) || len(v.Relationships) != len(o.Relationships) {
		return BoolValue(false)
	}
	for i := range v.Nodes {
		r := v.Nodes[i].Equal(o.Nodes[i])
		if IsNull(r) {
			return Null
		}
		if !IsTruthy(r) {
			return BoolValue(false)
		}
	}
	for i := range v.Relationships {
		r := v.Relationships[i].Equal(o.Relationships[i])
		if IsNull(r) {
			return Null
		}
		if !IsTruthy(r) {
			return BoolValue(false)
		}
	}
	return BoolValue(true)
}

// ─────────────────────────────────────────────────────────────────────────────
// Compare — openCypher 9 total ordering
// ─────────────────────────────────────────────────────────────────────────────

// kindOrder returns the cross-type sort weight for ORDER BY. Lower weight
// sorts first. NULLs are last (highest weight).
//
// The weights encode the ascending global sort order of disjoint types defined
// by CIP2016-06-14 ("Orderability"):
//
//	Map(0) < Node(1) < Relationship(2) < List(3) < Path(4) <
//	DateTime(5) < LocalDateTime(6) < Date(7) < Time(8) < LocalTime(9) <
//	Duration(10) < String(11) < Boolean(12) < Float(13) = Integer(13) <
//	Null(99)
//
// Map, Node, and Relationship are the CIP's three MAP sub-types, in that
// order. Integer and Float share one weight because the CIP defines a single
// NUMBER type; [Compare] orders two numbers by magnitude, with NaN the largest,
// before kindOrder is consulted. Every temporal type sits below String, so no
// value is ordered after NaN except null, as the CIP requires.
//
// Flat lookup over every known kind; splitting hides the order table.
func kindOrder(k Kind) int {
	switch k {
	case KindMap:
		return 0
	case KindNode:
		return 1
	case KindRelationship:
		return 2
	case KindList:
		return 3
	case KindPath:
		return 4
	case KindPoint:
		// After PATH and before the temporal types (Neo4j Cypher 5 manual,
		// "Equality, ordering, and comparison of value types"; rmp #2048).
		return 5
	case KindDateTime:
		return 6
	case KindLocalDateTime:
		return 7
	case KindDate:
		return 8
	case KindTime:
		return 9
	case KindLocalTime:
		return 10
	case KindDuration:
		return 11
	case KindString:
		return 12
	case KindBool:
		return 13
	case KindFloat, KindInteger:
		return 14
	case KindNull:
		return 99
	default:
		return 100
	}
}

// Compare returns -1, 0, or +1 following openCypher 9 ORDER BY semantics.
// NULLs sort after all non-null values. Values of different non-null types
// are ordered by kindOrder. Values of the same type use natural ordering.
//
// Note: this is a total order for sorting purposes only; it does not
// replace [Value.Equal] for predicate evaluation.
func Compare(a, b Value) int {
	ka, kb := a.Kind(), b.Kind()

	// NULL handling: sort last.
	if ka == KindNull && kb == KindNull {
		return 0
	}
	if ka == KindNull {
		return 1
	}
	if kb == KindNull {
		return -1
	}

	// Number tier: Integer and Float are a SINGLE orderable type
	// (CIP2016-06-14), compared by magnitude as if promoted to unlimited
	// precision — NOT by kind weight. Without this, every Float sorts below
	// every Integer regardless of value (#1789).
	if (ka == KindInteger || ka == KindFloat) && (kb == KindInteger || kb == KindFloat) {
		return compareNumericCross(a, b)
	}

	// Different non-null types: order by kind weight.
	oa, ob := kindOrder(ka), kindOrder(kb)
	if oa != ob {
		if oa < ob {
			return -1
		}
		return 1
	}

	// Same type: delegate to the per-kind helper.
	return compareSameKind(ka, a, b)
}

// cmpInt64 returns -1, 0, or +1 for two int64 values.
func cmpInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// cmpFloat64 returns -1, 0, or +1 for two float64 values, with explicit
// NaN handling. openCypher 9 §3.4.4 places NaN AFTER every finite number in
// the ASC ordering (and therefore before all finite numbers in DESC). The
// raw `<`/`>` operators return false for any comparison involving NaN, so a
// naïve implementation would treat NaN as equal to every value and leave
// sort order undefined; explicit checks below make NaN sort last among
// floats.
func cmpFloat64(a, b float64) int {
	aNaN := math.IsNaN(a)
	bNaN := math.IsNaN(b)
	if aNaN && bNaN {
		return 0
	}
	if aNaN {
		return 1
	}
	if bNaN {
		return -1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// compareNumericCross orders two values both known to be Integer or Float as a
// single Number tier (CIP2016-06-14): by magnitude, as if both were promoted to
// unlimited precision. NaN sorts after every number (consistent with cmpFloat64).
func compareNumericCross(a, b Value) int {
	switch av := a.(type) {
	case IntegerValue:
		switch bv := b.(type) {
		case IntegerValue:
			return cmpInt64(int64(av), int64(bv))
		case FloatValue:
			return cmpInt64Float64(int64(av), float64(bv))
		}
	case FloatValue:
		switch bv := b.(type) {
		case IntegerValue:
			return -cmpInt64Float64(int64(bv), float64(av))
		case FloatValue:
			return cmpFloat64(float64(av), float64(bv))
		}
	}
	// Unreachable: caller guarantees both kinds are Integer or Float.
	return 0
}

// cmpInt64Float64 compares an int64 against a float64 EXACTLY, returning -1, 0,
// or +1 (i relative to f). Per CIP2016-06-14 the two are compared as unlimited-
// precision numbers, so we cannot simply do float64(i) < f when |i| ≥ 2^53
// (where the int→float conversion loses precision). NaN sorts after all numbers,
// matching cmpFloat64's ASC placement.
func cmpInt64Float64(i int64, f float64) int {
	if math.IsNaN(f) {
		return -1 // i precedes NaN (NaN sorts last)
	}
	if math.IsInf(f, 1) {
		return -1
	}
	if math.IsInf(f, -1) {
		return 1
	}
	// Fast, exact path: |i| ≤ 2^53 ⇒ float64(i) is exact.
	const exact = int64(1) << 53
	if i >= -exact && i <= exact {
		return cmpFloat64(float64(i), f)
	}
	// Large magnitude: compare via the integral part of f. Floats this large
	// have no fractional part, but guard the int64 conversion against overflow
	// (2^63 is exactly representable; maxint64 = 2^63−1 is not, so any f ≥ 2^63
	// strictly exceeds every int64, and any f < −2^63 is below every int64).
	fl := math.Floor(f)
	const twoTo63 = 9223372036854775808.0 // 2^63
	if fl >= twoTo63 {
		return -1 // i < f
	}
	if fl < -twoTo63 {
		return 1 // i > f
	}
	fi := int64(fl)
	if i != fi {
		return cmpInt64(i, fi)
	}
	// Integer parts equal; a positive fractional part makes f the larger value.
	if f > fl {
		return -1
	}
	return 0
}

// intEqualsFloat reports whether the integer i and the float f denote the exact
// same number, per the CIP2016-06-14 unlimited-precision numeric equality that
// openCypher mandates for cross-type INTEGER↔FLOAT comparison. A float with a
// fractional part, a NaN, an ±Inf, or a whole value outside int64 range is never
// equal to any integer; a whole float within int64 range equals the integer
// with that exact value.
//
// It is the single source of truth for cross-type numeric equality: the `=`
// operator ([IntegerValue.Equal] / [FloatValue.Equal]), list/map element
// equality, DISTINCT/grouping equivalence ([Equivalent]), and HashJoin key
// matching all inherit their exactness from here. It shares [cmpInt64Float64]
// with [Compare], so value equality and ORDER BY agree exactly on the Number
// tier: intEqualsFloat is true iff cmpInt64Float64 reports the two as
// ordering-equal. The pre-2^53 lossy `float64(i) == f` path this replaced
// wrongly equated e.g. int 2^53+1 (not representable as float64) with float
// 2^53.0.
func intEqualsFloat(i int64, f float64) bool {
	return cmpInt64Float64(i, f) == 0
}

// cmpUint64 returns -1, 0, or +1 for two uint64 values.
func cmpUint64(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// compareSameKind compares two non-null values that are already known to share
// the same Kind. Extracted from [Compare] to keep cyclomatic complexity within
// the project's gocyclo limit (≤15).
//
// One branch per kind; the table is the entire point of the function — extraction would obscure the per-kind comparator wiring.
func compareSameKind(k Kind, a, b Value) int {
	switch k {
	case KindInteger:
		return cmpInt64(int64(a.(IntegerValue)), int64(b.(IntegerValue))) //nolint:forcetypeassert // kind pre-checked
	case KindFloat:
		return cmpFloat64(float64(a.(FloatValue)), float64(b.(FloatValue))) //nolint:forcetypeassert // kind pre-checked
	case KindString:
		as, bs := string(a.(StringValue)), string(b.(StringValue)) //nolint:forcetypeassert // kind pre-checked
		if as < bs {
			return -1
		}
		if as > bs {
			return 1
		}
		return 0
	case KindBool:
		return compareBool(bool(a.(BoolValue)), bool(b.(BoolValue))) //nolint:forcetypeassert // kind pre-checked
	case KindList:
		return compareList(nil, a.(ListValue), b.(ListValue)) //nolint:forcetypeassert // kind pre-checked
	case KindNode:
		// A node is a NodeValue or a lazy node (rmp #3339): both order by id.
		ia, _ := LazyNodeID(a)
		ib, _ := LazyNodeID(b)
		return cmpUint64(ia, ib)
	case KindRelationship:
		return cmpUint64(a.(RelationshipValue).ID, b.(RelationshipValue).ID) //nolint:forcetypeassert // kind pre-checked
	case KindPath:
		return comparePath(a.(PathValue), b.(PathValue)) //nolint:forcetypeassert // kind pre-checked
	case KindMap:
		return compareMap(nil, a.(MapValue), b.(MapValue)) //nolint:forcetypeassert // kind pre-checked
	case KindDate:
		da, db := a.(DateValue), b.(DateValue) //nolint:forcetypeassert // kind pre-checked
		if c := cmpInt64(int64(da.Year), int64(db.Year)); c != 0 {
			return c
		}
		if c := cmpInt64(int64(da.Month), int64(db.Month)); c != 0 {
			return c
		}
		return cmpInt64(int64(da.Day), int64(db.Day))
	case KindLocalDateTime:
		// t.Compare avoids the int64 overflow that UnixNano hits for
		// year 0001 or year 9999 (the TCK has scenarios at both).
		la, lb := a.(LocalDateTimeValue), b.(LocalDateTimeValue) //nolint:forcetypeassert // kind pre-checked
		return la.T.Compare(lb.T)
	case KindDateTime:
		da, db := a.(DateTimeValue), b.(DateTimeValue) //nolint:forcetypeassert // kind pre-checked
		return da.T.Compare(db.T)
	case KindLocalTime:
		la, lb := a.(LocalTimeValue), b.(LocalTimeValue) //nolint:forcetypeassert // kind pre-checked
		return cmpInt64(la.Nanos, lb.Nanos)
	case KindTime:
		ta, tb := a.(TimeValue), b.(TimeValue) //nolint:forcetypeassert // kind pre-checked
		return cmpInt64(ta.instant(), tb.instant())
	case KindPoint:
		return comparePoint(a.(PointValue), b.(PointValue)) //nolint:forcetypeassert // kind pre-checked
	case KindDuration:
		// Durations have no natural total ordering; use component-wise lex.
		da, db := a.(DurationValue), b.(DurationValue) //nolint:forcetypeassert // kind pre-checked
		if c := cmpInt64(da.Months, db.Months); c != 0 {
			return c
		}
		if c := cmpInt64(da.Days, db.Days); c != 0 {
			return c
		}
		if c := cmpInt64(da.Seconds, db.Seconds); c != 0 {
			return c
		}
		return cmpInt64(int64(da.Nanos), int64(db.Nanos))
	}
	return 0
}

// compareBool compares two booleans: false < true.
func compareBool(a, b bool) int {
	if a == b {
		return 0
	}
	if !a {
		return -1
	}
	return 1
}

// compareList compares two ListValues lexicographically. The result means nothing once w
// has stopped, as that of compareMap.
func compareList(w *Work, al, bl ListValue) int {
	minLen := len(al)
	if len(bl) < minLen {
		minLen = len(bl)
	}
	for i := range minLen {
		if w.Stopped(1) {
			return 0
		}
		if c := CompareWork(w, al[i], bl[i]); c != 0 {
			return c
		}
	}
	if len(al) < len(bl) {
		return -1
	}
	if len(al) > len(bl) {
		return 1
	}
	return 0
}

// compareMap orders two maps: the one with fewer entries first, then, at the
// smallest key where they differ, the one that has that key, or the order of its
// two values. That is the element-wise comparison of the entries sorted by key,
// without sorting them. It returns 0 exactly when the maps are [Equivalent]
// (CIP2016-06-14: equivalent values share one position in the order).
func compareMap(w *Work, am, bm MapValue) int {
	if len(am) != len(bm) {
		return cmpInt64(int64(len(am)), int64(len(bm)))
	}
	var at string // the smallest key found to differ, when c != 0
	c := 0
	for k, av := range am {
		if w.Stopped(1) {
			return 0
		}
		if c != 0 && k >= at {
			continue
		}
		d := -1
		if bv, ok := bm[k]; ok {
			d = CompareWork(w, av, bv)
		}
		if d != 0 {
			at, c = k, d
		}
	}
	for k := range bm {
		if c != 0 && k >= at {
			continue
		}
		if _, ok := am[k]; !ok {
			at, c = k, 1
		}
	}
	return c
}

// comparePath compares two PathValues by node count, then element-wise by ID.
func comparePath(ap, bp PathValue) int {
	if len(ap.Nodes) != len(bp.Nodes) {
		if len(ap.Nodes) < len(bp.Nodes) {
			return -1
		}
		return 1
	}
	for i := range ap.Nodes {
		if c := Compare(ap.Nodes[i], bp.Nodes[i]); c != 0 {
			return c
		}
	}
	for i := range ap.Relationships {
		if c := Compare(ap.Relationships[i], bp.Relationships[i]); c != 0 {
			return c
		}
	}
	return 0
}
