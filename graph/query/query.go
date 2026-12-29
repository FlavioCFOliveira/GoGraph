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
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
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
	return propeq.Equal(v, p.expected)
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
//   - Two DateTime, or two Time, are equal when they are the same instant, whatever
//     their offsets and zones, as in Cypher (rmp #4025).
//   - Two lists are equal when they have one length and their elements are equal, so
//     a list that holds NaN equals nothing.
//   - STRING, BOOLEAN, BYTES and TIME are equal within their own kind. Note
//     that openCypher's equatability is WIDER than its comparability, so for
//     these kinds this predicate matches where the degenerate [WithRange]
//     [v, v] is refused: they are equatable but not ordered scalars.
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

// seedChunkSize is the flush threshold of the id buffer a [StorePattern] seed
// adds to its bitmap with AddMany: 4096 ids (32 KiB) keeps the intermediate
// allocation bounded regardless of graph size while amortising the per-call
// overhead of roaring AddMany.
const seedChunkSize = 4096
