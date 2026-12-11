// Package lpgbuild lets store/bulkimport drive the private-build mode of
// graph/lpg without it being part of the module's public API (rmp #3305,
// rmp #3306).
//
// # What the build mode is
//
// A bulk import builds a graph no reader can reach until it is published:
// [Begin] takes a FRESH graph — one that has never been written — and turns
// its versioning substrate off for the build, so no write records an MVCC
// version, a commit record or a write stamp that no reader could ever consult.
// [Builder.Arm] turns the substrate back on once the build is complete, before
// the graph is handed to anyone. The armed graph is an ordinary graph: every
// value written during the build is base state, visible to every snapshot.
//
// The exception to rmp #2311 (MVCC is mandatory) is bounded by construction:
//
//   - Begin refuses a graph that has ever been written, so no graph a reader
//     has seen, and no published graph, can be disarmed;
//   - nothing turns an armed graph's versioning off again — Arm is the only
//     transition, and a Builder that has armed refuses every further write;
//   - the only caller is store/bulkimport, whose Builder keeps the graph
//     private until Finish, which arms it.
//
// [Builder.AddEdge] is the fused relationship append: the relationship's slot,
// stable handle, instance type and every property in one adjacency append,
// with no per-edge copy of the source's label or property columns.
//
// # Mechanism
//
// graph/lpg registers [Register]'s function from an init function, the pattern
// internal/lpgrestore documents. The registered function returns, for any
// instantiation of *lpg.Graph, a value of an unexported lpg type whose exported
// methods satisfy [Builder] for that instantiation, recovered by one type
// assertion in [Begin].
//
// # Concurrency
//
// The registration is written once during package initialisation and is
// read-only afterwards. A Builder is NOT safe for concurrent use, exactly as
// the bulkimport Builder that owns it.
package lpgbuild

import (
	"errors"
	"fmt"
)

// ErrNotFresh is returned by [Begin] for a graph that has already been
// written: only a graph no reader has ever seen may be built unversioned.
var ErrNotFresh = errors.New("lpgbuild: graph is not fresh")

// ErrArmed is returned by every [Builder] write after [Builder.Arm].
var ErrArmed = errors.New("lpgbuild: build already armed")

// Prop is one property of a relationship written by [Builder.AddEdge]. V is
// lpg.PropertyValue.
type Prop[V any] struct {
	Value V
	Key   string
}

// Builder is the private-build view of one graph.
type Builder[N comparable, W any, V any] interface {
	// AddEdge appends a relationship from src to dst with weight w, a fresh
	// stable handle, relType as its instance type ("" for none) and props as
	// its properties (keys distinct), in one append. It returns the handle.
	AddEdge(src, dst N, w W, relType string, props []Prop[V]) (uint64, error)
	// Arm turns the graph's versioning back on. It must be called exactly once,
	// after the last write and before the graph is shared.
	Arm()
}

// begin is the registered implementation of [Begin].
var begin func(g any) (any, error)

// Register installs fn as the implementation of [Begin]. graph/lpg calls it
// once, from an init function; a second call panics. Not safe for concurrent
// use.
func Register(fn func(g any) (any, error)) {
	if begin != nil {
		panic("lpgbuild: Register called twice")
	}
	begin = fn
}

// Begin disarms the fresh graph g (an *lpg.Graph[N, W]) for a private build
// and returns its Builder. It returns an error wrapping [ErrNotFresh] when g has
// been written. A missing registration or a mismatched instantiation is a
// programming error and panics.
func Begin[N comparable, W any, V any](g any) (Builder[N, W, V], error) {
	if begin == nil {
		panic("lpgbuild: no implementation registered")
	}
	x, err := begin(g)
	if err != nil {
		return nil, err
	}
	b, ok := x.(Builder[N, W, V])
	if !ok {
		panic(fmt.Sprintf("lpgbuild: %T is not a Builder for this instantiation", x))
	}
	return b, nil
}
