package search

// source.go — the adjacency source of the class-A (frontier-local) algorithms
// (sprint 382 task 3461, catalogue need N78; docs/research/sprint-382/
// phase2-gap-analysis.md §4.2 class A, §4.4; decisions D2b, D11a, D18).
//
// A class-A algorithm — a traversal or a point-to-point search — visits only
// the frontier it grows, so on a store larger than RAM it runs directly over
// storage cursors instead of over a whole-graph CSR projection. The
// [AdjacencySource] interface is the one adjacency those algorithms read
// through: [CSRSource] serves it from an in-RAM [csr.CSR], [CursorSource] from
// the paged store's kernel cursors at one snapshot. The *Source entry points
// keep their working state (visited sets, distances, predecessors, queues) in
// maps keyed by node id, sized by what they reach rather than by the id space,
// and charge it to a memtrack account before it grows (D11a).
//
// The existing *csr.CSR entry points are untouched: they keep their concrete,
// allocation-free inner loops, with no interface dispatch per edge.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

var (
	// ErrSourceBusy ends an iteration of an [AdjacencySource] that was
	// started while another iteration of the same source was still open: it
	// yields nothing.
	// A source holds one traversal at a time; the open iteration continues
	// and the source's Err reports this error once it ends.
	ErrSourceBusy = errors.New("search: adjacency source already iterating")
	// ErrNoReverse ends an In iteration of a [CSRSource] built without a
	// reverse CSR over a forward CSR not known to be symmetric.
	ErrNoReverse = errors.New("search: adjacency source has no reverse adjacency")
	// ErrNoBudget is returned by a *Source entry point given a nil memory
	// account: algorithm state must be charged to the shared budget (D11a).
	ErrNoBudget = storeproj.ErrNoBudget
	// ErrSourceConfig is returned by [NewCursorSource] for a missing kernel.
	ErrSourceConfig = errors.New("search: invalid adjacency source configuration")
)

// Arc is one relationship of a node as an [AdjacencySource] yields it.
//
// Arc is a plain value and safe for concurrent use.
type Arc[W any] struct {
	// To is the other endpoint: the target of an out-arc, the source of an
	// in-arc, the node itself for a self-loop.
	To graph.NodeID
	// Weight is the relationship's weight; the zero W for a weightless
	// source.
	Weight W
	// Rel is the relationship id (D6b): the CSR handle for a [CSRSource]
	// (0 when the CSR carries no handles), the store's relationship id for
	// a [CursorSource].
	Rel uint64
}

// AdjacencySource is the adjacency a class-A algorithm reads: the out-arcs
// and in-arcs of one node at a time (D2b: iterators plus Err).
//
// Out and In return a sequence over the arcs of node; ranging over it
// performs the read. The sequence belongs to that node and direction: one that
// is kept, or ranged over again, yields the arcs of that node whatever Out and
// In were asked for since. A sequence ends early on an error, which Err then
// reports; Err is reset when an iteration starts. A source holds one iteration
// at a time: ranging over another sequence of it while one is open yields
// nothing and leaves [ErrSourceBusy] in Err.
//
// Implementations are not safe for concurrent use; one goroutine owns a
// source for the duration of an algorithm. ctx bounds the I/O the reads
// perform.
type AdjacencySource[W any] interface {
	// Has reports whether node exists: within the id range of a CSR,
	// present at the snapshot of a store.
	Has(ctx context.Context, node graph.NodeID) (bool, error)
	// Out returns the out-arcs of node.
	Out(ctx context.Context, node graph.NodeID) iter.Seq[Arc[W]]
	// In returns the in-arcs of node.
	In(ctx context.Context, node graph.NodeID) iter.Seq[Arc[W]]
	// Err returns the error that ended the last iteration, or nil.
	Err() error
}

// nodeArcs names the in-arcs or the out-arcs of one node of s, for the loops of
// the algorithms, which range over each. A sequence that Out or In returns
// through the interface is a closure of its own (rmp #4103), an allocation for
// every node they expand; each allocates nothing for the two sources of this
// package. Only their exact types are taken: a type that embeds one of them may
// have an Out of its own.
type nodeArcs[W any] struct {
	s    AdjacencySource[W]
	ctx  context.Context //nolint:containedctx // the arguments of one Out or In call, used by the statement that builds it
	node graph.NodeID
	in   bool
}

// each yields the arcs, as ranging over the sequence of Out or In does.
func (a nodeArcs[W]) each(yield func(Arc[W]) bool) {
	switch s := a.s.(type) {
	case *CSRSource[W]:
		s.walk(a.node, a.in, yield)
	case *CursorSource[W]:
		s.walk(a.ctx, a.node, direction(a.in), yield)
	default:
		if a.in {
			s.In(a.ctx, a.node)(yield)
		} else {
			s.Out(a.ctx, a.node)(yield)
		}
	}
}

// direction is the kernel's name of the in-arcs or the out-arcs.
func direction(in bool) record.Direction {
	if in {
		return record.Incoming
	}
	return record.Outgoing
}

// CSRSource is the [AdjacencySource] of an in-RAM CSR: out-arcs from the
// forward CSR, in-arcs from its reverse ([csr.CSR.BuildReverse]), or from the
// forward CSR itself when it is symmetric by construction.
//
// A CSRSource is owned by one goroutine and is not safe for concurrent use;
// the CSRs it reads are immutable and may be shared by any number of sources.
// Out and In allocate one function value, and none where the compiler inlines
// the call into the range statement, as it does on a *CSRSource.
type CSRSource[W any] struct {
	fwd, rev *csr.CSR[W]

	busy bool
	err  error
}

// NewCSRSource returns the source of fwd, with rev as its reverse. rev may be
// nil: a forward CSR known to be symmetric ([csr.CSR.KnownSymmetric]) serves
// as its own reverse; otherwise In ends with [ErrNoReverse].
func NewCSRSource[W any](fwd, rev *csr.CSR[W]) *CSRSource[W] {
	if rev == nil && fwd.KnownSymmetric() {
		rev = fwd
	}
	return &CSRSource[W]{fwd: fwd, rev: rev}
}

// Has reports whether node lies within the forward CSR's id range — the
// condition under which every *csr.CSR entry point expands a node.
func (s *CSRSource[W]) Has(_ context.Context, node graph.NodeID) (bool, error) {
	return uint64(node) < uint64(s.fwd.MaxNodeID()), nil
}

// Out returns the out-arcs of node in forward-CSR order.
func (s *CSRSource[W]) Out(_ context.Context, node graph.NodeID) iter.Seq[Arc[W]] {
	return func(yield func(Arc[W]) bool) { s.walk(node, false, yield) }
}

// In returns the in-arcs of node in reverse-CSR order.
func (s *CSRSource[W]) In(_ context.Context, node graph.NodeID) iter.Seq[Arc[W]] {
	return func(yield func(Arc[W]) bool) { s.walk(node, true, yield) }
}

// Err returns the error that ended the last iteration, or nil.
func (s *CSRSource[W]) Err() error { return s.err }

// walk is one iteration: it yields the arcs of node from the forward CSR, or
// from the reverse one.
func (s *CSRSource[W]) walk(node graph.NodeID, reverse bool, yield func(Arc[W]) bool) {
	if s.busy {
		s.err = ErrSourceBusy
		return
	}
	c := s.fwd
	if reverse {
		c = s.rev
	}
	if c == nil {
		s.err = ErrNoReverse
		return
	}
	s.busy, s.err = true, nil
	defer func() { s.busy = false }()
	verts := c.VerticesSlice()
	id := uint64(node)
	if id+1 >= uint64(len(verts)) {
		return
	}
	edges, weights, handles := c.EdgesSlice(), c.WeightsSlice(), c.HandlesSlice()
	for k := verts[id]; k < verts[id+1]; k++ {
		a := Arc[W]{To: edges[k]}
		if weights != nil {
			a.Weight = weights[k]
		}
		if handles != nil {
			a.Rel = handles[k]
		}
		if !yield(a) {
			return
		}
	}
}

// CursorConfig configures [NewCursorSource].
//
// A CursorConfig is a plain value; NewCursorSource copies Types.
type CursorConfig[W any] struct {
	// Kernel is the store's cursor API. Required.
	Kernel *kernel.Kernel
	// Snapshot is the reader's snapshot; the caller pins it for the life of
	// the source.
	Snapshot mvcc.Snapshot
	// Types are the relationship type token ids traversed; empty traverses
	// every type.
	Types []uint32
	// Decode decodes relationship weights (D18: from the adjacency copy word
	// when the store copies weights, from the relationship record
	// otherwise). nil yields the zero W and reads no weight.
	Decode storecsr.WeightDecoder[W]
	// Revoked, optional, reports whether the snapshot has been revoked by the
	// undo retention budget. The source validates after reading: each arc and
	// each Has answer is checked before it is handed on, and so is the end of
	// the arcs; a revoked snapshot ends the iteration with an error wrapping
	// mvcc.ErrSnapshotTooOld.
	Revoked func() bool
}

// CursorSource is the [AdjacencySource] of the paged store at one snapshot:
// out-arcs and in-arcs from the kernel's traversal cursor (record.Outgoing
// reads OUT then LOOP, record.Incoming reads LOOP then IN, so a self-loop is
// one out-arc and one in-arc), in the kernel's order (type, segment,
// neighbour, relationship id).
//
// A CursorSource is owned by one goroutine and is not safe for concurrent use.
// It holds pooled kernel cursors until [CursorSource.Close]. In the steady
// state (cached pages, D18 weight copy or no weights) an iteration allocates
// nothing beyond the function value of Out or In, and not that one where the
// compiler inlines the call into the range statement, as it does on a
// *CursorSource.
type CursorSource[W any] struct {
	k       *kernel.Kernel
	snap    mvcc.Snapshot
	types   []uint32
	decode  storecsr.WeightDecoder[W]
	revoked func() bool

	nc   *kernel.NodeCursor
	trav *kernel.RelTraversalCursor
	rel  *kernel.RelCursor // weight reads without the D18 copy; nil otherwise

	busy bool
	err  error
	wbuf [8]byte
}

// NewCursorSource returns the source of cfg's store at cfg.Snapshot. It fails
// with an error wrapping [ErrSourceConfig] when cfg.Kernel is nil.
func NewCursorSource[W any](cfg CursorConfig[W]) (*CursorSource[W], error) {
	if cfg.Kernel == nil {
		return nil, fmt.Errorf("%w: nil kernel", ErrSourceConfig)
	}
	s := &CursorSource[W]{
		k:       cfg.Kernel,
		snap:    cfg.Snapshot,
		types:   append([]uint32(nil), cfg.Types...),
		decode:  cfg.Decode,
		revoked: cfg.Revoked,
		nc:      cfg.Kernel.NodeCursor(),
		trav:    cfg.Kernel.RelTraversalCursor(),
	}
	if s.decode != nil && !cfg.Kernel.WeightCopy() {
		s.rel = cfg.Kernel.RelCursor()
	}
	return s, nil
}

// Close returns the source's cursors to their kernel. The source must not be
// used afterwards; Close is idempotent.
func (s *CursorSource[W]) Close() {
	if s.nc != nil {
		s.nc.Close()
		s.nc = nil
	}
	if s.trav != nil {
		s.trav.Close()
		s.trav = nil
	}
	if s.rel != nil {
		s.rel.Close()
		s.rel = nil
	}
}

// Has reports whether node exists at the source's snapshot.
func (s *CursorSource[W]) Has(ctx context.Context, node graph.NodeID) (bool, error) {
	ok, err := s.nc.Single(ctx, s.snap, uint64(node))
	if err != nil {
		return false, storeerr.Map(s.fail(err))
	}
	if err := s.validate(); err != nil {
		return false, err
	}
	return ok, nil
}

// Out returns the out-arcs of node: its outgoing relationships and its
// self-loops.
func (s *CursorSource[W]) Out(ctx context.Context, node graph.NodeID) iter.Seq[Arc[W]] {
	return func(yield func(Arc[W]) bool) { s.walk(ctx, node, record.Outgoing, yield) }
}

// In returns the in-arcs of node: its self-loops and its incoming
// relationships.
func (s *CursorSource[W]) In(ctx context.Context, node graph.NodeID) iter.Seq[Arc[W]] {
	return func(yield func(Arc[W]) bool) { s.walk(ctx, node, record.Incoming, yield) }
}

// Err returns the error that ended the last iteration, or nil.
func (s *CursorSource[W]) Err() error { return storeerr.Map(s.err) }

// walk is one iteration: it yields the arcs of node in direction dir.
func (s *CursorSource[W]) walk(ctx context.Context, node graph.NodeID, dir record.Direction, yield func(Arc[W]) bool) {
	if s.busy {
		s.err = ErrSourceBusy
		return
	}
	s.busy, s.err = true, nil
	defer func() { s.busy = false }()
	s.trav.Init(ctx, s.snap, uint64(node), dir, s.types)
	for s.trav.Next() {
		a := Arc[W]{To: graph.NodeID(s.trav.Other()), Rel: s.trav.RelID()}
		if s.decode != nil {
			w, err := s.weight(ctx, a.Rel)
			if err != nil {
				// After a revocation the record can be gone, or be another one.
				if verr := s.validate(); verr != nil {
					err = verr
				}
				s.err = err
				return
			}
			a.Weight = w
		}
		if err := s.validate(); err != nil {
			s.err = err
			return
		}
		if !yield(a) {
			return
		}
	}
	if err := s.trav.Err(); err != nil {
		s.err = s.fail(err)
		return
	}
	// A revoked snapshot can end the arcs too early (rmp #4078).
	if err := s.validate(); err != nil {
		s.err = err
	}
}

// weight decodes the weight of the traversal's current relationship rel.
func (s *CursorSource[W]) weight(ctx context.Context, rel uint64) (W, error) {
	var zero W
	if s.rel == nil {
		word, ok := s.trav.Weight()
		if !ok {
			return zero, fmt.Errorf("search: relationship %d carries no adjacency weight copy", rel)
		}
		binary.LittleEndian.PutUint64(s.wbuf[:], word)
		w, err := s.decode(s.wbuf[:])
		if err != nil {
			return zero, fmt.Errorf("search: relationship %d weight: %w", rel, err)
		}
		return w, nil
	}
	found, err := s.rel.Single(ctx, s.snap, rel)
	if err != nil {
		return zero, s.fail(err)
	}
	if !found {
		return zero, fmt.Errorf("search: relationship %d in adjacency but absent at the snapshot", rel)
	}
	w, err := s.decode(s.rel.Weight())
	if err != nil {
		return zero, fmt.Errorf("search: relationship %d weight: %w", rel, err)
	}
	return w, nil
}

// validate reports a revoked snapshot.
func (s *CursorSource[W]) validate() error {
	if s.revoked != nil && s.revoked() {
		return fmt.Errorf("search: %w", mvcc.ErrSnapshotTooOld)
	}
	return nil
}

// fail returns a cursor error, or the revocation in its place: a read made
// after the snapshot was revoked may fail for that reason alone.
func (s *CursorSource[W]) fail(err error) error {
	if verr := s.validate(); verr != nil {
		return verr
	}
	return fmt.Errorf("search: %w", err)
}

// ----------------------------------------------------------------------------
// Algorithm state accounting (D11a).

// budgetChunk is the reservation granularity of [stateBudget]: one account
// operation per 64 KiB of state instead of one per entry.
const budgetChunk = 64 << 10

// stateBudget charges an algorithm's working state to a memtrack account
// before the state grows. It reserves in [budgetChunk] steps, falling back to
// the exact deficit when a whole chunk is refused, and returns everything on
// release. It is owned by one algorithm call.
type stateBudget struct {
	acct *memtrack.Account
	held int64 // bytes reserved from acct
	used int64 // bytes charged
}

func newStateBudget(acct *memtrack.Account) (stateBudget, error) {
	if acct == nil {
		return stateBudget{}, ErrNoBudget
	}
	return stateBudget{acct: acct}, nil
}

// charge accounts n more bytes, reserving from the account when they exceed
// what is held. A refusal charges nothing and returns an error wrapping
// memtrack.ErrPoolExhausted.
func (b *stateBudget) charge(n int64) error {
	if n <= 0 {
		return nil
	}
	if b.used > math.MaxInt64-n {
		return fmt.Errorf("search: algorithm state: %w", memtrack.ErrPoolExhausted)
	}
	need := b.used + n - b.held
	if need > 0 {
		step := max(need, budgetChunk)
		if err := b.acct.Reserve(step); err != nil {
			if step == need {
				return fmt.Errorf("search: algorithm state: %w", err)
			}
			if err := b.acct.Reserve(need); err != nil {
				return fmt.Errorf("search: algorithm state: %w", err)
			}
			step = need
		}
		b.held += step
	}
	b.used += n
	return nil
}

// uncharge accounts n bytes freed; the reservation stays held as headroom.
func (b *stateBudget) uncharge(n int64) { b.used = max(b.used-n, 0) }

// admit charges a container growing to n entries of unit bytes each, where
// *peak is the entry count already charged; containers that are cleared and
// refilled keep their backing, so only growth past the peak is charged.
func (b *stateBudget) admit(n int, peak *int, unit int64) error {
	if n <= *peak {
		return nil
	}
	if err := b.charge(int64(n-*peak) * unit); err != nil {
		return err
	}
	*peak = n
	return nil
}

// release returns everything reserved.
func (b *stateBudget) release() {
	if b.held > 0 {
		b.acct.Release(b.held)
	}
	b.held, b.used = 0, 0
}

// mapUnit is the bytes charged per entry of a map[graph.NodeID]V: key, value
// and control byte, doubled for the swiss table's load factor and growth
// headroom.
//
// unsafe.Sizeof is used only to size a reservation; no pointer is converted.
func mapUnit[V any]() int64 {
	var v V
	return 2 * int64(unsafe.Sizeof(graph.NodeID(0))+unsafe.Sizeof(v)+1)
}

// sliceUnit is the bytes charged per element of an appended []E: the element,
// doubled for append's capacity growth.
func sliceUnit[E any]() int64 {
	var e E
	return 2 * int64(unsafe.Sizeof(e))
}

// ----------------------------------------------------------------------------
// Sparse single-source result.

// srcEntry is the state of one reached node of a single-source search.
type srcEntry[W Weight] struct {
	dist   W
	parent graph.NodeID
	done   bool // settled (Dijkstra) or queued (Bellman-Ford)
	count  uint32
}

// SourceDistances is the result of a single-source shortest-path query over an
// [AdjacencySource] ([DijkstraSource], [BellmanFordSource]): the distance and
// predecessor of every reached node, held in a map sized by the reach rather
// than by the id space. It holds the memory reservation of that map until
// [SourceDistances.Release].
//
// A SourceDistances is immutable once returned and safe for concurrent reads
// by any number of goroutines; Release is idempotent and safe for concurrent
// use.
type SourceDistances[W Weight] struct {
	src  graph.NodeID
	m    map[graph.NodeID]srcEntry[W]
	acct *memtrack.Account
	held atomic.Int64
}

// Source returns the source node the distances are anchored to.
func (d *SourceDistances[W]) Source() graph.NodeID { return d.src }

// Len returns the number of reached nodes, the source included.
func (d *SourceDistances[W]) Len() int { return len(d.m) }

// Distance returns the cost of the shortest path from the source to node and
// true when node was reached, or the zero W and false otherwise.
func (d *SourceDistances[W]) Distance(node graph.NodeID) (W, bool) {
	e, ok := d.m[node]
	return e.dist, ok
}

// Path returns the shortest path from the source to node, both included, by
// walking the predecessor chain: nil when node was not reached, {src} when
// node is the source. The slice is freshly allocated.
func (d *SourceDistances[W]) Path(node graph.NodeID) []graph.NodeID {
	if _, ok := d.m[node]; !ok {
		return nil
	}
	length := 1
	for cur := node; cur != d.src; length++ {
		cur = d.m[cur].parent
	}
	out := make([]graph.NodeID, length)
	cur := node
	for i := length - 1; i > 0; i-- {
		out[i] = cur
		cur = d.m[cur].parent
	}
	out[0] = d.src
	return out
}

// Release returns the reservation of the result's map to its account. Call
// it once the result is no longer used; reads stay valid afterwards but the
// budget no longer counts the map.
func (d *SourceDistances[W]) Release() {
	if n := d.held.Swap(0); n > 0 {
		d.acct.Release(n)
	}
}

// newSourceDistances hands m and the reservation b holds for it to a result.
// b is left empty.
func newSourceDistances[W Weight](src graph.NodeID, m map[graph.NodeID]srcEntry[W], b *stateBudget) *SourceDistances[W] {
	d := &SourceDistances[W]{src: src, m: m, acct: b.acct}
	d.held.Store(b.held)
	b.held, b.used = 0, 0
	return d
}

// pathFromParents walks parent links from dst back to src through m and
// returns the path src … dst, freshly allocated.
func pathFromParents[V any](m map[graph.NodeID]V, parent func(V) graph.NodeID, src, dst graph.NodeID) []graph.NodeID {
	length := 1
	for cur := dst; cur != src; length++ {
		cur = parent(m[cur])
	}
	out := make([]graph.NodeID, length)
	cur := dst
	for i := length - 1; i > 0; i-- {
		out[i] = cur
		cur = parent(m[cur])
	}
	out[0] = src
	return out
}

// checkArcWeight rejects a weight a non-negative shortest-path search cannot
// relax: NaN or ±Inf ([ErrInvalidInput], floating-point W only) and a weight
// below zero ([ErrNegativeWeight]).
func checkArcWeight[W Weight](w W) error {
	if floatInvalid(w) {
		return ErrInvalidInput
	}
	var zero W
	if w < zero {
		return ErrNegativeWeight
	}
	return nil
}
