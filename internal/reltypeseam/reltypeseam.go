// Package reltypeseam lets the Cypher engine ask graph/lpg whether ONE adjacency
// slot carries a relationship type, by the same per-slot rule MATCH and the
// typed-degree rewrites apply, without that read being part of the module's
// public API (rmp #3310).
//
// # Why this package exists
//
// A relationship's type is resolved per slot: a by-handle record is
// authoritative for its slot, else the slot's label column, else the pair's
// overflow list (lpg's slotCarriesTypeAsOf). The public pair-level read,
// lpg.ReadView.EdgeLabels, returns only the column and overflow union, so a
// relationship typed by handle alone — every relationship store/bulkimport and
// store/txn create — was invisible to the pattern evaluator's type gate, and
// `WHERE (a)-[:T]->()` answered false where MATCH found the relationship.
//
// Exporting the per-slot read from graph/lpg would widen the module's public
// API, a decision reserved to the user. The read is an unexported method of
// every lpg.ReadView instantiation; graph/lpg registers it here from an init
// function, and Go's internal-package rule keeps this package importable only
// from inside the module. internal/edgepropseam follows the same reasoning.
//
// # Mechanism
//
// This package cannot import graph/lpg (graph/lpg imports it), so the
// registered function takes the view as an any. [SlotCarriesType] forwards to
// it; the registered function recovers the view with one interface assertion
// per call, which does not allocate.
//
// # Concurrency
//
// The registration is written once during package initialisation, before any
// goroutine of the program can call [SlotCarriesType], and is read-only
// afterwards. [SlotCarriesType] has the concurrency contract of the registered
// read: safe for concurrent use.
package reltypeseam

import "github.com/FlavioCFOliveira/GoGraph/graph"

// SlotTypeFunc is the registered per-slot read: it reports whether the slot of
// the directed pair (srcID → dstID) whose stable handle is handle and whose
// label-column cell is cell carries the relationship type relType, as view sees
// it.
type SlotTypeFunc func(view any, srcID, dstID graph.NodeID, handle uint64, cell, relType uint32) bool

// slotType holds the registered read. Written once by [Register] during package
// initialisation; read-only afterwards.
var slotType SlotTypeFunc

// Register installs fn as the per-slot type read. graph/lpg calls it once, from
// an init function. A second registration, or a nil fn, is a programming error
// and panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(fn SlotTypeFunc) {
	if fn == nil {
		panic("reltypeseam: Register called with a nil function")
	}
	if slotType != nil {
		panic("reltypeseam: Register called twice")
	}
	slotType = fn
}

// SlotCarriesType reports whether the slot of view — an *lpg.ReadView of any
// instantiation — towards dstID from srcID, identified by its stable handle
// (0 for a slot without one) and its label-column cell, both read from the same
// entry version of srcID at view's instant, carries the relationship type whose
// registry id is relType. It allocates nothing.
//
// A missing registration is a programming error and panics: with graph/lpg
// linked in, its init has always registered before any caller runs.
//
// Safe for concurrent use.
func SlotCarriesType(view any, srcID, dstID graph.NodeID, handle uint64, cell, relType uint32) bool {
	if slotType == nil {
		panic("reltypeseam: no per-slot type read registered")
	}
	return slotType(view, srcID, dstID, handle, cell, relType)
}
