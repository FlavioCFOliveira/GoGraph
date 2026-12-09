// Package inedgeseam lets the Cypher pattern evaluator ask whether ANY source
// of an in-edge into a node passes a test, at a read view's instant, stopping
// at the first that does — without materialising, sorting and allocating the
// node's in-neighbour list, and without that read being part of the module's
// public API (rmp #3331).
//
// # Why this package exists
//
// The public in-neighbour read, lpg.Graph.InNeighbourIDsAsOf, returns a fresh,
// deduplicated slice in graph.Mapper.Walk order: it copies the in-edge index,
// sorts it, and allocates the result on every call. An existence pattern
// predicate such as `WHERE (e)<-[:AWARDED_BY]-(:Contract)` needs neither the
// order nor the list — only whether one source qualifies — yet paid that cost
// on every row (portal-base Q077: 2.36 GiB allocated, 73 % of its CPU).
//
// Exporting an enumeration from graph/adjlist and graph/lpg would widen the
// module's public API, a decision reserved to the user. The enumeration is an
// unexported method of every adjlist.AdjList and lpg.ReadView instantiation;
// each package registers it here from an init function, and Go's
// internal-package rule keeps this package importable only from inside the
// module. internal/reltypeseam and internal/scalarseam follow the same
// reasoning.
//
// # Mechanism
//
// graph/adjlist registers the index walk ([AdjFunc]); graph/lpg registers the
// view-level read ([ViewFunc]), which turns its snapshot into the visibility
// verdict the walk takes and calls [AnyInSourceAdj]. The Cypher engine calls
// [AnyInSource]. Neither package can be imported here (both import this
// package), so the registered functions take the adjacency and the view as an
// any and recover them with one interface assertion per call, which does not
// allocate.
//
// The caller passes a [Scratch] it owns and reuses across calls, so a call
// allocates nothing once the scratch has grown to the largest in-degree seen,
// and a [Visitor] — an interface rather than a func value, so that a visitor
// held by pointer does not escape to the heap per call.
//
// # Concurrency
//
// The registrations are written once during package initialisation, before any
// goroutine of the program can call [AnyInSource], and are read-only
// afterwards. [AnyInSource] is safe for concurrent use with distinct Scratch
// values; a Scratch must not be shared by concurrent calls.
package inedgeseam

import (
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// Visitor receives the in-edge sources of one [AnyInSource] call.
type Visitor interface {
	// VisitInSource is called with one source holding an arc into the node, as
	// the read view resolves it; it returns true to stop the walk. Each source
	// is visited at most once per call, in no particular order, and never with
	// the node itself.
	VisitInSource(src graph.NodeID) (stop bool)
}

// AdjFunc is graph/adjlist's walk: it visits each distinct source of an arc
// into dst — the stored arcs when visible is nil, else the arcs visible says a
// reader resolves — and reports whether v stopped the walk. adj is an
// *adjlist.AdjList of any instantiation.
type AdjFunc func(adj any, dst graph.NodeID, visible func(*mvcc.CommitInfo, uint64) bool, sc *Scratch, v Visitor) bool

// ViewFunc is graph/lpg's read: [AdjFunc] at the instant of view, an
// *lpg.ReadView of any instantiation.
type ViewFunc func(view any, dst graph.NodeID, sc *Scratch, v Visitor) bool

var (
	adjFn  AdjFunc
	viewFn ViewFunc
)

// RegisterAdj records graph/adjlist's walk. It must be called once, from
// graph/adjlist's package initialisation; a nil fn or a second call is a
// programming error and panics.
func RegisterAdj(fn AdjFunc) {
	if fn == nil {
		panic("inedgeseam: RegisterAdj called with a nil function")
	}
	if adjFn != nil {
		panic("inedgeseam: RegisterAdj called twice")
	}
	adjFn = fn
}

// RegisterView records graph/lpg's read. It must be called once, from
// graph/lpg's package initialisation; a nil fn or a second call is a
// programming error and panics.
func RegisterView(fn ViewFunc) {
	if fn == nil {
		panic("inedgeseam: RegisterView called with a nil function")
	}
	if viewFn != nil {
		panic("inedgeseam: RegisterView called twice")
	}
	viewFn = fn
}

// AnyInSourceAdj forwards to the registered [AdjFunc]. It panics when none is
// registered, which can only be a programming error: a caller holding an
// adjacency has linked graph/adjlist, whose initialisation registers it.
func AnyInSourceAdj(adj any, dst graph.NodeID, visible func(*mvcc.CommitInfo, uint64) bool, sc *Scratch, v Visitor) bool {
	if adjFn == nil {
		panic("inedgeseam: no adjacency walk registered")
	}
	return adjFn(adj, dst, visible, sc, v)
}

// AnyInSource visits the sources of the arcs into dst as view resolves them,
// stopping when v returns true, and reports whether it did. It panics when no
// read is registered, which can only be a programming error: a caller holding
// a read view has linked graph/lpg, whose initialisation registers it.
func AnyInSource(view any, dst graph.NodeID, sc *Scratch, v Visitor) bool {
	if viewFn == nil {
		panic("inedgeseam: no view read registered")
	}
	return viewFn(view, dst, sc, v)
}

// Scratch is the caller-owned working memory of one [AnyInSource] call: the
// candidate sources copied out of the in-edge index, and a set that admits each
// source once. Reusing one Scratch across calls makes a call allocation-free
// once it has grown to the largest in-degree seen. The zero value is ready to
// use. A Scratch is not safe for concurrent use.
type Scratch struct {
	cands []Candidate
	// seen is an open-addressing set of source+1 (0 marks an empty cell); its
	// length is a power of two at least twice the number of candidates.
	seen []uint64
}

// Candidate is one source the walk must consider: Live reports whether the
// in-edge index's present membership holds it, as opposed to a removal a
// snapshot reader may still see.
type Candidate struct {
	Src  graph.NodeID
	Live bool
}

// Reset empties the scratch for a new call and returns its candidate buffer,
// empty, for the walk to append to.
func (s *Scratch) Reset() []Candidate { return s.cands[:0] }

// Keep stores the buffer the walk appended to, so that its capacity is reused,
// and prepares the admission set for n candidates.
func (s *Scratch) Keep(cands []Candidate) {
	s.cands = cands
	n := 2 * len(cands)
	size := 8
	for size < n {
		size <<= 1
	}
	if cap(s.seen) < size {
		s.seen = make([]uint64, size)
		return
	}
	s.seen = s.seen[:size]
	clear(s.seen)
}

// Admit reports whether src has not been admitted since the last [Scratch.Keep],
// and admits it. The set is sized by Keep, so it never fills.
func (s *Scratch) Admit(src graph.NodeID) bool {
	key := uint64(src) + 1
	mask := uint64(len(s.seen) - 1) //nolint:gosec // G115: Keep sizes seen to a power of two >= 8
	// Fibonacci hashing spreads the sharded NodeID layout, whose low bits are
	// the Mapper shard, across the table.
	for i := (key * 0x9E3779B97F4A7C15) >> 32 & mask; ; i = (i + 1) & mask {
		switch s.seen[i] {
		case 0:
			s.seen[i] = key
			return true
		case key:
			return false
		}
	}
}
