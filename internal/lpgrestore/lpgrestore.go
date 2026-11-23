// Package lpgrestore lets the snapshot loader reach the bulk per-pair edge
// property restore of graph/lpg without that entry point being part of the
// module's public API (rmp #3130).
//
// # Why this package exists
//
// The restore is implemented by an unexported method of lpg.Graph, because it is
// a load-path primitive, not an operation the module offers its users. Its only
// caller, store/snapshot ApplyPropertiesToGraph, lives in another package and
// cannot name an unexported method. Go's internal-package rule makes this
// package importable only from inside the GoGraph module, so it can carry the
// entry point between the two packages without widening the public API. The
// same reasoning motivates internal/planseam and internal/sortseam.
//
// # Mechanism
//
// graph/lpg registers its implementation once, from an init function, through
// [Register]. A function value cannot be generic, and this package cannot
// import graph/lpg (lpg imports it), so the registered function takes the graph
// as an any and the record type is parameterised by the property-value type:
// lpg and store/snapshot both use [EdgeProperty] instantiated with
// lpg.PropertyValue, which is one type. [RestoreEdgeProperties] recovers the
// typed function with one type assertion per call, which does not allocate.
//
// # Concurrency
//
// The registration is written once during package initialisation, before any
// goroutine of the program can call [RestoreEdgeProperties], and is read-only
// afterwards. [RestoreEdgeProperties] has the concurrency contract of the
// registered implementation: safe for concurrent use.
package lpgrestore

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// EdgeProperty is one per-pair edge property assignment: Value under Key on the
// directed edge from the call's source node to Dst. V is lpg.PropertyValue.
type EdgeProperty[V any] struct {
	Value V
	Key   string
	Dst   graph.NodeID
}

// restore holds the registered implementation, a
// func(g any, src graph.NodeID, props []EdgeProperty[V]) error. Written once by
// [Register] during package initialisation; read-only afterwards.
var restore any

// Register installs fn as the restore implementation. graph/lpg calls it once,
// from an init function. A second registration is a programming error and
// panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(fn any) {
	if restore != nil {
		panic("lpgrestore: Register called twice")
	}
	restore = fn
}

// RestoreEdgeProperties applies props, in order, to the edges out of src in g,
// with the result of one lpg.Graph.SetEdgeProperty per element in the same
// order, and publishes them as one write. g must be an *lpg.Graph. It returns
// the implementation's error: a refusal wrapping lpg.ErrDirectWriteConflict
// while another transaction holds an uncommitted write on src's adjacency.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func RestoreEdgeProperties[V any](g any, src graph.NodeID, props []EdgeProperty[V]) error {
	fn, ok := restore.(func(any, graph.NodeID, []EdgeProperty[V]) error)
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no restore registered for value type %T", *new(V)))
	}
	return fn(g, src, props)
}
