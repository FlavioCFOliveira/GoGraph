// Package query provides a fluent, type-safe programmatic API for
// expressing MATCH-style pattern queries against a labelled property graph.
//
// The API is intentionally minimal: it covers the "MATCH (n:Label1) WHERE
// n.prop = v RETURN n" pattern and its single-hop extension
// "(:Label1)-[]->(:Label2)". Multi-hop chains compose via repeated
// [StorePattern.Out] / [StorePattern.Vertex] calls. A [StoreEngine] runs the
// patterns against the paged storage engine (graph/lpg/paged) that backs every
// [lpg.Graph]; see store.go for how each step reads the store.
//
// # Concurrency
//
// A [StoreEngine] is safe for concurrent use by any number of goroutines. A
// [StorePattern] is a single MATCH expression under construction, pinned at
// one snapshot: it is mutated in place by each builder call and is NOT safe
// for concurrent use — a StorePattern is owned by one goroutine. The
// predicates built by [WithLabel], [WithProperty] and [WithRange] are
// immutable values, safe for concurrent use.
package query

import (
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Predicate is the type-safe interface a Vertex constraint implements. A
// [StorePattern] evaluates only the predicates built by [WithLabel],
// [WithProperty] and [WithRange] (any other is [ErrUnsupportedPredicate]),
// against its own snapshot. Match evaluates the predicate on its own: it
// reports whether the node with backend id id (the id [graph.View.Nodes] and
// the by-id readers of [lpg.Graph] use) satisfies it at g's newest committed
// state, through the lossy by-id readers of [lpg.Graph] (a read failure reads
// as an absent label or property).
type Predicate[N comparable, W any] interface {
	Match(g *lpg.Graph[N, W], id graph.NodeID) bool
}

// withLabel matches nodes carrying a given label.
type withLabel[N comparable, W any] struct{ name string }

func (p withLabel[N, W]) Match(g *lpg.Graph[N, W], id graph.NodeID) bool {
	return g.HasNodeLabelByID(id, p.name)
}

// WithLabel returns a [Predicate] selecting nodes carrying the
// given label.
func WithLabel[N comparable, W any](name string) Predicate[N, W] {
	return withLabel[N, W]{name: name}
}

// withProperty matches nodes whose given property is EQUAL to an expected
// PropertyValue under openCypher's equality relation — see [equalValue] for
// which relation that is and how it treats NaN.
type withProperty[N comparable, W any] struct {
	expected lpg.PropertyValue
	key      string
}

func (p withProperty[N, W]) Match(g *lpg.Graph[N, W], id graph.NodeID) bool {
	v, ok := g.NodePropertyByID(id, p.key)
	if !ok {
		return false
	}
	return equalValue(v, p.expected)
}

// WithProperty returns a [Predicate] selecting nodes whose named property is
// EQUAL to the given expected value.
//
// # Equality semantics
//
// The relation is openCypher EQUALITY, not comparability and not equivalence:
//
//   - INTEGER and FLOAT are one numeric kind, compared EXACTLY. An
//     [lpg.Int64Value] of 5 is equal to an [lpg.Float64Value] of 5, and an
//     int64 is never widened to float64, so 4611686018427387905 and
//     4611686018427387900 stay distinct even though both round to 2^62.
//   - A NaN expected value is equal to nothing, and nothing is equal to a
//     NaN-valued property — including another NaN. Equality is the relation in
//     which NaN = NaN is FALSE; under equivalence it is true, and that other
//     relation is not what this predicate implements.
//   - STRING, BOOLEAN, BYTES and TIME are equal within their own kind. Note
//     that openCypher's equatability is WIDER than its comparability, so for
//     these kinds this predicate matches where the degenerate [WithRange]
//     [v, v] does not: they are equatable but not ordered scalars.
//   - Every other cross-kind pair is not equal. INTEGER x FLOAT is the sole
//     off-diagonal entry openCypher unifies, so a number is never equal to a
//     string.
//
// # Index acceleration
//
// When the store has a property index covering the predicate's (label,
// property) pair and the same [StorePattern.Vertex] call constrains that label,
// the pattern narrows its working set with one index seek before the per-node
// comparison, which still runs over what the seek left; the answer is identical
// to the answer the same query returns with no index present.
func WithProperty[N comparable, W any](key string, expected lpg.PropertyValue) Predicate[N, W] {
	return withProperty[N, W]{key: key, expected: expected}
}

// equalValue reports whether a and b are EQUAL under openCypher's equality
// relation.
//
// # Which relation this is
//
// Equality, comparability and equivalence all unify INTEGER and FLOAT, and this
// is the EQUALITY one. The three differ in two ways that matter here:
//
//   - At NaN. Under equality NaN = NaN is FALSE, which is the IEEE-754 outcome
//     openCypher adopts. Under EQUIVALENCE it is TRUE — a value set folds NaN
//     onto itself (cypher/exec/constraints.go floatCanonicalKey) — so that
//     canonical-key path must never be reused as an equality comparator.
//     [compareValues] returns ok=false for a NaN operand, which is exactly the
//     equality answer: not equal.
//   - In WIDTH. openCypher's equatability is WIDER than its comparability.
//     [lpg.PropBool], [lpg.PropBytes] and [lpg.PropTime] values are equal to
//     themselves here, while [compareValues] reports every pair over them as
//     unordered, so no [WithRange] over them can hold. That divergence between
//     an equality and a degenerate range is a property of the two relations and
//     is deliberate.
//
// # INTEGER and FLOAT are one numeric kind for equality (#2601)
//
// A numeric pair — INTEGER/INTEGER, FLOAT/FLOAT, or one of each — is routed
// through [compareValues], the SAME exact comparator [valueInRange] uses. That
// is what makes an equality and the degenerate range [v, v] agree over every
// orderable value, which they did not between #2600 (which unified the range)
// and #2601 (which unified this).
//
// It is EXACT: an int64 is never widened to float64, so 4611686018427387905 and
// 4611686018427387900 stay distinct from each other and from 2^62 even though
// all three share one float64. Every other cross-kind pair — a number against a
// string above all — is not equal, since INTEGER x FLOAT is the sole
// off-diagonal entry openCypher unifies.
func equalValue(a, b lpg.PropertyValue) bool {
	ak, bk := a.Kind(), b.Kind()
	if isNumericKind(ak) && isNumericKind(bk) {
		c, ok := compareValues(a, b)
		return ok && c == 0
	}
	if ak != bk {
		return false
	}
	switch ak {
	case lpg.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return x == y
	case lpg.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return x == y
	case lpg.PropTime:
		x, _ := a.Time()
		y, _ := b.Time()
		return x.Equal(y)
	case lpg.PropTemporal:
		// Same value in the same representation, as the tagged strings temporals
		// were stored as before rmp #3186 compared.
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return x == y
	case lpg.PropPoint:
		x, _ := a.Point()
		y, _ := b.Point()
		return x == y
	case lpg.PropBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i] != y[i] {
				return false
			}
		}
		return true
	}
	return false
}

// seedChunkSize is the flush threshold of the id buffer a [StorePattern] seed
// adds to its bitmap with AddMany: 4096 ids (32 KiB) keeps the intermediate
// allocation bounded regardless of graph size while amortising the per-call
// overhead of roaring AddMany.
const seedChunkSize = 4096
