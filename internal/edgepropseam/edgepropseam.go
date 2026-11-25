// Package edgepropseam lets the Cypher engine stream one relationship's
// properties out of graph/lpg, and the snapshot writer stream the properties of
// a pair's slots that carry no stable handle, without either read being part of
// the module's public API (rmp #2919, rmp #3137, rmp #3138).
//
// # Why this package exists
//
// A relationship's properties are the cells of its adjacency slot. The public
// by-handle read, lpg.ReadView.EdgePropertiesByHandle, returns a freshly
// allocated map, and the Cypher engine re-keys every entry of that map into an
// expr map of its own, so each relationship it materialises paid for a map it
// discarded at once: `WITH r RETURN r.w` measured +20% ns/op and +65% B/op for
// it (rmp #2919). The streaming read below visits the cells instead.
//
// Exporting that read from graph/lpg would widen the module's public API, a
// decision reserved to the user. The read is an unexported method of every
// lpg.ReadView instantiation; graph/lpg registers it here from an init
// function, and Go's internal-package rule keeps this package importable only
// from inside the module. The same reasoning motivates internal/lpgrestore,
// internal/planseam and internal/sortseam.
//
// # Mechanism
//
// A function value cannot be generic, and this package cannot import graph/lpg
// (graph/lpg imports it), so the registered function takes the view as an any
// and is parameterised by the property-value type V, which is lpg.PropertyValue
// for every caller. [ForEachEdgePropertyByHandle] recovers the typed function
// with one type assertion per call, which does not allocate.
//
// # Concurrency
//
// The handle-less read, [ForEachHandlelessEdgeProperty], is registered the same
// way. A version-6 snapshot stores every handled slot's properties once, in
// edgehandles.bin, so properties.bin carries edge records only for the slots
// without a handle; the writer needs exactly their coalesce, which no public
// read returns.
//
// The registrations are written once during package initialisation, before any
// goroutine of the program can call an entry point, and are read-only
// afterwards. Each entry point has the concurrency contract of the registered
// read: safe for concurrent use, with no lock held across visit.
package edgepropseam

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// byHandle holds the registered read, a
// func(view any, srcID, dstID graph.NodeID, handle uint64, visit func(name string, v V)) bool.
// Written once by [Register] during package initialisation; read-only afterwards.
var byHandle any

// Register installs fn as the streaming by-handle read. graph/lpg calls it once,
// from an init function. A second registration is a programming error and
// panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(fn any) {
	if byHandle != nil {
		panic("edgepropseam: Register called twice")
	}
	byHandle = fn
}

// ForEachEdgePropertyByHandle invokes visit once per property of the
// relationship whose stable handle is handle on the directed pair (srcID,
// dstID), as view — an *lpg.ReadView of any instantiation — sees it, and
// reports whether a slot of srcID towards dstID carries handle. A found slot
// with no property visits nothing and reports true; a nil visit only probes.
// It allocates nothing of its own and holds no lock across visit.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func ForEachEdgePropertyByHandle[V any](view any, srcID, dstID graph.NodeID, handle uint64, visit func(name string, v V)) bool {
	fn, ok := byHandle.(func(any, graph.NodeID, graph.NodeID, uint64, func(string, V)) bool)
	if !ok {
		panic(fmt.Sprintf("edgepropseam: no by-handle read registered for value type %T", *new(V)))
	}
	return fn(view, srcID, dstID, handle, visit)
}

// handleless holds the registered handle-less read, a
// func(g any, srcID, dstID graph.NodeID, snap any, visit func(name string, v V)).
// Written once by [RegisterHandleless] during package initialisation; read-only
// afterwards.
var handleless any

// RegisterHandleless installs fn as the handle-less read. graph/lpg calls it
// once, from an init function. A second registration is a programming error and
// panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterHandleless(fn any) {
	if handleless != nil {
		panic("edgepropseam: RegisterHandleless called twice")
	}
	handleless = fn
}

// ForEachHandlelessEdgeProperty invokes visit once per property of each slot of
// srcID towards dstID in g, an *lpg.Graph of any instantiation, that carries no
// stable handle, in slot order, as the source's adjacency entry stood at snap,
// an *lpg.Snapshot (nil reads the stored entry). A caller keeping the last value
// per key obtains the per-pair coalesce over those slots. It holds no lock
// across visit.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func ForEachHandlelessEdgeProperty[V any](g any, srcID, dstID graph.NodeID, snap any, visit func(name string, v V)) {
	fn, ok := handleless.(func(any, graph.NodeID, graph.NodeID, any, func(string, V)))
	if !ok {
		panic(fmt.Sprintf("edgepropseam: no handle-less read registered for value type %T", *new(V)))
	}
	fn(g, srcID, dstID, snap, visit)
}
