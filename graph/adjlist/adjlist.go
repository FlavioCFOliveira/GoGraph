// Package adjlist provides a mutable, sharded, in-memory adjacency-list builder.
//
// AdjList assembles a directed graph incrementally — for a CSR projection
// ([github.com/FlavioCFOliveira/GoGraph/graph/csr.BuildFromAdjList]), a graph
// generator, or an interchange reader or writer under graph/io — before it is
// frozen into an immutable CSR view for analytics. It is not a storage engine:
// it has no persistence, no transactions and no version history. The labelled
// property graph and its durable storage live in
// [github.com/FlavioCFOliveira/GoGraph/graph/lpg].
//
// It stores directed edges only: every edge is one src→dst slot in src's
// entry. Every graph is a multigraph: each AddEdge appends a new edge with its
// own stable handle, so parallel edges and self-loops are always kept. An
// undirected view of the graph is an analytics projection built over the frozen
// CSR ([github.com/FlavioCFOliveira/GoGraph/graph/csr.CSR.BuildSymmetric]), never
// a mode of this builder.
//
// # Storage and concurrency
//
// Storage is split into 256 independently locked shards aligned with the
// [graph.Mapper]'s sharding (the low 8 bits of every NodeID identify the
// shard). Within a shard, adjacency entries are indexed by the intra-shard
// component of the NodeID — a direct slice access with no map lookup.
//
// Reads (HasEdge, Neighbours, LoadEntry, Order, Size) are lock-free: a reader
// performs one atomic load of the shard's slot array, one atomic load of the
// slot, and reads the immutable entry the slot points at.
//
// Writes (AddEdge, RemoveEdge) take the shard mutex, build a new entry with the
// modification applied, and publish its pointer with one atomic store.
// Concurrent readers therefore observe either the entry before the write or the
// entry after it, never a partial one.
//
// The yield callback of [AdjList.Neighbours] iterates over slices owned by an
// immutable entry and may safely call any other AdjList operation; no lock is
// held during yield.
package adjlist

import (
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// ErrShardFull is returned by [AdjList.AddEdge] when the shard responsible for
// the source node would have to grow beyond [Config.MaxShardCapacity]. Callers
// inspect it with [errors.Is]; no edge is published and the size counter is not
// advanced when it is returned.
var ErrShardFull = errors.New("adjlist: shard capacity exhausted")

// shardCount is the number of independently locked stripes used by AdjList. It
// mirrors [graph.NodeID]'s shard encoding, so the low 8 bits of any NodeID
// identify its shard directly.
const (
	shardCount = 256
	shardMask  = shardCount - 1
	shardBits  = 8

	// initialShardCap is the initial capacity of a shard's slot array. Shards
	// grow as new NodeIDs land in them.
	initialShardCap = 16
)

// Config selects the variant of graph implemented by an [AdjList].
//
// The zero value builds a directed multigraph with unbounded shards and a
// weight column. Every graph is a directed multigraph: each AddEdge appends a
// new edge, so there is no option selecting direction or multiplicity.
//
// Config is a plain value and safe for concurrent use.
type Config struct {
	// MaxShardCapacity, when > 0, caps the number of node slots any individual
	// shard may grow to. AddEdge returns [ErrShardFull] when storing the source
	// node's entry would grow its shard past the cap; the AdjList adjacency is
	// left unchanged. The default (0) places no upper bound.
	MaxShardCapacity int

	// Weightless, when true, builds a graph that carries NO per-edge weight: the
	// weight column is never allocated, the weight argument of
	// [AdjList.AddEdge] is ignored, and [AdjList.LoadEntry] and
	// [AdjList.LoadEntryH] return a nil weights slice. Every edge reads as
	// having the zero value of W (not 1), the all-zero case the immutable CSR
	// snapshot encodes for a weightless graph.
	//
	// Structure-only algorithms (BFS, DFS, connectivity, PageRank) are
	// unaffected. Weight-consuming algorithms (Dijkstra, A*, Bellman-Ford,
	// minimum spanning tree, max-flow) see every weight as 0, which yields
	// degenerate all-zero distances; do not enable Weightless for a graph
	// queried with a weighted algorithm.
	Weightless bool
}

// AdjList is a mutable adjacency-list graph generic over the user node type N
// and the edge weight type W. Construct one with [New].
//
// Concurrency: AdjList is safe for any number of concurrent readers (HasEdge,
// Neighbours, LoadEntry, LoadEntryH, EntryViewAsOf, Order, Size, MaxNodeID) and
// concurrent writers (AddNode, AddEdge, AddEdgeH, RemoveEdge,
// RemoveEdgeByHandle). Writers landing in the same shard serialise on that
// shard's mutex; readers never take a mutex.
//
// Bounded growth: when [Config.MaxShardCapacity] is set, AddEdge returns
// [ErrShardFull] instead of growing the affected shard past the cap.
//
// NodeID stability: NodeIDs assigned by the Mapper are never reused. Removing
// an edge does not remove its endpoints from the Mapper, so a NodeID stays
// valid for the lifetime of the AdjList.
type AdjList[N comparable, W any] struct {
	shards [shardCount]adjShard[W]

	mapper *graph.Mapper[N]

	cfg Config

	size atomic.Uint64

	// handleSeq mints stable per-slot edge handles. Every handle is
	// handleSeq.Add(1), so handles begin at 1 and are never reused. Every slot
	// carries a handle, so an edge keeps one identity when a sibling parallel
	// edge is removed and the entry is compacted.
	handleSeq atomic.Uint64
}

// adjShard is one independently locked stripe of the adjacency list.
//
// slotsRef points at the shard's slot array; each element holds a pointer to
// an immutable [adjEntry]. Writers serialise on mu and publish entries with an
// atomic store; readers load the array and the slot atomically without mu.
type adjShard[W any] struct {
	slotsRef atomic.Pointer[shardSlots]
	mu       sync.Mutex
}

// shardSlots holds the slot-pointer array of a shard. The array is never
// resized in place: growth publishes a fresh, larger shardSlots, so a reader
// holding an older array keeps a stable slice header.
type shardSlots struct {
	slots []unsafe.Pointer // each element holds *adjEntry[W]
}

// adjEntry is an immutable snapshot of a node's outgoing adjacency. Once an
// entry is published to a shard slot its visible slices [0:len] are never
// mutated; a write publishes a new entry. This makes the read path lock-free.
//
// Adjacency is kept unsorted and HasEdge scans linearly; a sorted run is a
// property of the CSR snapshot ([github.com/FlavioCFOliveira/GoGraph/graph/csr.OrderRuns]),
// not of this builder.
//
// weights is nil for a weightless graph and the same length as neighbours
// otherwise. handles is the same length as neighbours and carries the stable
// handle of each slot; compaction keeps every surviving slot's handle.
type adjEntry[W any] struct {
	neighbours []graph.NodeID
	weights    []W
	handles    []uint64
}

// New returns an empty AdjList configured by cfg.
func New[N comparable, W any](cfg Config) *AdjList[N, W] {
	return &AdjList[N, W]{
		mapper: graph.NewMapper[N](),
		cfg:    cfg,
	}
}

// Mapper returns the underlying [graph.Mapper] that translates between
// user-facing N values and compact NodeIDs.
func (a *AdjList[N, W]) Mapper() *graph.Mapper[N] {
	return a.mapper
}

// Order returns the number of distinct nodes currently referenced, read from
// the underlying [graph.Mapper]. Implements [graph.Graph].
func (a *AdjList[N, W]) Order() uint64 { return uint64(a.mapper.Len()) }

// Size returns the number of edges currently in the graph; every parallel edge
// counts. Implements [graph.Graph].
func (a *AdjList[N, W]) Size() uint64 { return a.size.Load() }

// Weightless reports whether the graph carries no per-edge weight column (see
// [Config.Weightless]). The value is fixed at [New], so Weightless is safe to
// call concurrently with any other operation.
func (a *AdjList[N, W]) Weightless() bool { return a.cfg.Weightless }

// Config returns the [Config] the AdjList was constructed with. The
// configuration is fixed at [New], so Config is safe to call concurrently with
// any other operation.
func (a *AdjList[N, W]) Config() Config { return a.cfg }

// AddNode interns n if not already present. The node enters the adjacency list
// lazily on its first outgoing edge; interning is sufficient for
// [AdjList.Order] to count it. Implements [graph.Graph]; it never fails.
func (a *AdjList[N, W]) AddNode(n N) error { a.mapper.Intern(n); return nil }

// HasEdge reports whether an edge from src to dst is present. It is lock-free
// and allocation-free. Implements [graph.Graph].
func (a *AdjList[N, W]) HasEdge(src, dst N) bool {
	srcID, ok := a.mapper.Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := a.mapper.Lookup(dst)
	if !ok {
		return false
	}
	e := loadEntry[W](&a.shards[srcID&shardMask], uint64(srcID)>>shardBits)
	if e == nil {
		return false
	}
	for _, n := range e.neighbours {
		if n == dstID {
			return true
		}
	}
	return false
}

// AddEdge inserts a directed edge from src to dst with weight w, interning the
// endpoints if they are not yet known, and stamps a fresh stable handle on it.
// Implements [graph.Graph].
//
// AddEdge returns [ErrShardFull] when [Config.MaxShardCapacity] is set and the
// source node's shard would have to grow past the cap. In that case no edge is
// published and the size counter is not advanced; the endpoints may remain
// interned in the [graph.Mapper].
func (a *AdjList[N, W]) AddEdge(src, dst N, w W) error {
	return a.addEdge(src, dst, w, a.NextHandle())
}

// NextHandle mints a fresh stable edge handle, never zero and never reused. A
// caller that must know an edge's handle before the write mints it here and
// passes it to [AdjList.AddEdgeH].
//
// Safe for concurrent use.
func (a *AdjList[N, W]) NextHandle() uint64 { return a.handleSeq.Add(1) }

// AddEdgeH is [AdjList.AddEdge] with a caller-supplied stable edge handle. The
// handle is stored in the slot's handle column and is carried verbatim when a
// sibling slot is removed. AddEdgeH honours the same [ErrShardFull] contract as
// AddEdge. A repeated (src, dst) appends a parallel slot carrying its own
// handle.
func (a *AdjList[N, W]) AddEdgeH(src, dst N, w W, handle uint64) error {
	return a.addEdge(src, dst, w, handle)
}

// addEdge is the shared implementation of [AdjList.AddEdge] and
// [AdjList.AddEdgeH].
func (a *AdjList[N, W]) addEdge(src, dst N, w W, handle uint64) error {
	srcID := a.mapper.Intern(src)
	dstID := a.mapper.Intern(dst)
	if err := a.appendEdge(srcID, dstID, w, handle); err != nil {
		return err
	}
	a.size.Add(1)
	return nil
}

// growCap returns the next backing-array capacity to use when appending to a
// slice of length cur. Growth is geometric (×2) with a minimum of 4, giving
// amortised O(1) appends and O(log d) large allocations for a degree-d hub.
func growCap(cur int) int {
	if cur < 4 {
		return 4
	}
	return cur * 2
}

// appendEdge publishes a new entry for src that appends (dst, w, handle). It
// returns [ErrShardFull] when the shard would have to grow past
// [Config.MaxShardCapacity].
//
// When the current backing arrays have spare capacity the new entry reuses
// them: the new element is written at position len, which no reader of the
// current entry reads (readers iterate [0:len]), and that write is sequenced
// before the atomic store that publishes the new entry. Otherwise new arrays
// are allocated with geometric capacity.
func (a *AdjList[N, W]) appendEdge(src, dst graph.NodeID, w W, handle uint64) error {
	s := &a.shards[src&shardMask]
	intraIdx := uint64(src) >> shardBits
	s.mu.Lock()
	defer s.mu.Unlock()

	current := loadEntry[W](s, intraIdx)
	if current == nil {
		c := growCap(0)
		entry := &adjEntry[W]{
			neighbours: make([]graph.NodeID, 1, c),
			handles:    make([]uint64, 1, c),
		}
		entry.neighbours[0] = dst
		entry.handles[0] = handle
		if !a.cfg.Weightless {
			entry.weights = make([]W, 1, c)
			entry.weights[0] = w
		}
		return a.storeEntry(s, intraIdx, entry)
	}
	oldLen := len(current.neighbours)
	newLen := oldLen + 1

	if cap(current.neighbours) >= newLen && cap(current.handles) >= newLen &&
		(a.cfg.Weightless || cap(current.weights) >= newLen) {
		nb := current.neighbours[:newLen]
		nb[oldLen] = dst
		hs := current.handles[:newLen]
		hs[oldLen] = handle
		var ws []W
		if !a.cfg.Weightless {
			ws = current.weights[:newLen]
			ws[oldLen] = w
		}
		return a.storeEntry(s, intraIdx, &adjEntry[W]{neighbours: nb, weights: ws, handles: hs})
	}

	newCap := growCap(oldLen)
	newNb := make([]graph.NodeID, newLen, newCap)
	copy(newNb, current.neighbours)
	newNb[oldLen] = dst
	newH := make([]uint64, newLen, newCap)
	copy(newH, current.handles)
	newH[oldLen] = handle
	var newW []W
	if !a.cfg.Weightless {
		newW = make([]W, newLen, newCap)
		copy(newW, current.weights)
		newW[oldLen] = w
	}
	return a.storeEntry(s, intraIdx, &adjEntry[W]{neighbours: newNb, weights: newW, handles: newH})
}

// RemoveEdge removes one directed edge from src to dst (the first matching
// slot) if present. The endpoints remain in the graph. Implements
// [graph.Graph]; it never fails.
//
// RemoveEdge is safe for concurrent use.
func (a *AdjList[N, W]) RemoveEdge(src, dst N) error {
	a.removeEdge(src, dst, func(uint64) bool { return true })
	return nil
}

// RemoveEdgeByHandle removes the single directed-edge slot from src to dst
// whose stable handle equals handle, leaving every sibling parallel slot and
// its handle in place. It reports whether a slot was removed: false when no
// src→dst slot carries handle or an endpoint is unknown. The error result is
// always nil.
//
// RemoveEdgeByHandle is safe for concurrent use.
func (a *AdjList[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) (bool, error) {
	return a.removeEdge(src, dst, func(h uint64) bool { return h == handle }), nil
}

// removeEdge removes the first src→dst slot whose handle satisfies match and
// reports whether one was removed.
func (a *AdjList[N, W]) removeEdge(src, dst N, match func(handle uint64) bool) bool {
	srcID, ok := a.mapper.Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := a.mapper.Lookup(dst)
	if !ok {
		return false
	}
	s := &a.shards[srcID&shardMask]
	intraIdx := uint64(srcID) >> shardBits
	s.mu.Lock()
	defer s.mu.Unlock()

	current := loadEntry[W](s, intraIdx)
	if current == nil {
		return false
	}
	idx := -1
	for i, n := range current.neighbours {
		if n == dstID && match(current.handles[i]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	var next *adjEntry[W]
	if len(current.neighbours) > 1 {
		next = compactEntry(current, idx)
	}
	// The slot index is inside the current array, so storeEntry cannot grow the
	// shard and cannot fail.
	_ = a.storeEntry(s, intraIdx, next)
	a.size.Add(^uint64(0))
	return true
}

// compactEntry returns a new entry equal to current with the slot at idx
// excised. Every surviving slot keeps its original handle. idx must be a valid
// index in [0, len(current.neighbours)).
func compactEntry[W any](current *adjEntry[W], idx int) *adjEntry[W] {
	newNb := make([]graph.NodeID, len(current.neighbours)-1)
	copy(newNb, current.neighbours[:idx])
	copy(newNb[idx:], current.neighbours[idx+1:])
	newH := make([]uint64, len(current.handles)-1)
	copy(newH, current.handles[:idx])
	copy(newH[idx:], current.handles[idx+1:])
	var newW []W
	if current.weights != nil {
		newW = make([]W, len(current.weights)-1)
		copy(newW, current.weights[:idx])
		copy(newW[idx:], current.weights[idx+1:])
	}
	return &adjEntry[W]{neighbours: newNb, weights: newW, handles: newH}
}

// Neighbours returns an iterator over the out-neighbours of src and the weight
// of each connecting edge. The iterator reads one immutable entry of src;
// mutations of src after that load do not affect the iteration. Implements
// [graph.Graph].
//
// For a weightless graph (see [Config.Weightless]) every neighbour is yielded
// with the zero value of W.
func (a *AdjList[N, W]) Neighbours(src N) iter.Seq2[N, W] {
	return func(yield func(N, W) bool) {
		srcID, ok := a.mapper.Lookup(src)
		if !ok {
			return
		}
		e := loadEntry[W](&a.shards[srcID&shardMask], uint64(srcID)>>shardBits)
		if e == nil {
			return
		}
		var zero W
		for i, n := range e.neighbours {
			v, vok := a.mapper.Resolve(n)
			if !vok {
				continue
			}
			w := zero
			if e.weights != nil {
				w = e.weights[i]
			}
			if !yield(v, w) {
				return
			}
		}
	}
}

// MaxNodeID returns one more than the largest [graph.NodeID] assigned by the
// underlying Mapper: the natural size of a NodeID-indexed companion array (for
// example, the CSR offsets array).
func (a *AdjList[N, W]) MaxNodeID() graph.NodeID {
	return a.mapper.MaxNodeID()
}

// LoadEntry returns the neighbours and parallel weights of the node identified
// by id, or (nil, nil) if id has no outgoing edges. The slices belong to an
// immutable entry and must not be mutated by the caller. For a weightless graph
// (see [Config.Weightless]) weights is always nil.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) LoadEntry(id graph.NodeID) (neighbours []graph.NodeID, weights []W) {
	e := loadEntry[W](&a.shards[id&shardMask], uint64(id)>>shardBits)
	if e == nil {
		return nil, nil
	}
	return e.neighbours, e.weights
}

// LoadEntryH returns the neighbours, parallel weights and parallel stable
// handles of the node identified by id, or all nil if id has no outgoing edges.
// handles[i] is the handle of the edge to neighbours[i]. The slices belong to
// an immutable entry and must not be mutated by the caller. For a weightless
// graph (see [Config.Weightless]) weights is always nil.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) LoadEntryH(id graph.NodeID) (neighbours []graph.NodeID, weights []W, handles []uint64) {
	e := loadEntry[W](&a.shards[id&shardMask], uint64(id)>>shardBits)
	if e == nil {
		return nil, nil, nil
	}
	return e.neighbours, e.weights, e.handles
}

// loadEntry returns the entry published at intraIdx of s, or nil when the slot
// is empty or beyond the shard's array. It takes no lock: the array and the
// slot are both loaded atomically, and the entry they lead to is immutable.
func loadEntry[W any](s *adjShard[W], intraIdx uint64) *adjEntry[W] {
	ss := s.slotsRef.Load()
	if ss == nil || intraIdx >= uint64(len(ss.slots)) {
		return nil
	}
	p := atomic.LoadPointer(&ss.slots[intraIdx])
	if p == nil {
		return nil
	}
	return (*adjEntry[W])(p)
}

// storeEntry publishes entry (nil clears the slot) at intraIdx of s. The caller
// holds s.mu.
//
// When intraIdx lies inside the current array the slot is stored in place with
// an atomic store, paired with the atomic load in [loadEntry]. Otherwise a
// fresh, larger array carrying the current slots is built and published, so an
// array is never resized under a reader. It returns [ErrShardFull], changing
// nothing, when growth past [Config.MaxShardCapacity] would be needed.
func (a *AdjList[N, W]) storeEntry(s *adjShard[W], intraIdx uint64, entry *adjEntry[W]) error {
	cur := s.slotsRef.Load()
	if cur != nil && intraIdx < uint64(len(cur.slots)) {
		atomic.StorePointer(&cur.slots[intraIdx], unsafe.Pointer(entry)) //nolint:gosec // typed publication of *adjEntry[W]
		return nil
	}
	next, err := growShardLocked(intraIdx+1, a.cfg.MaxShardCapacity, cur)
	if err != nil {
		return err
	}
	next.slots[intraIdx] = unsafe.Pointer(entry) //nolint:gosec // typed publication of *adjEntry[W] into a fresh, unpublished array
	s.slotsRef.Store(next)
	return nil
}

// growShardLocked returns a fresh shardSlots of length at least minLen holding a
// copy of cur's slots, ready to publish. It returns [ErrShardFull], allocating
// nothing, when minLen exceeds maxCap (maxCap > 0). The caller holds the shard
// mutex, so no concurrent write targets cur while it is copied.
func growShardLocked(minLen uint64, maxCap int, cur *shardSlots) (*shardSlots, error) {
	if maxCap > 0 && minLen > uint64(maxCap) {
		return nil, ErrShardFull
	}
	var oldLen uint64
	if cur != nil {
		oldLen = uint64(len(cur.slots))
	}
	newLen := max(oldLen, initialShardCap)
	for newLen < minLen {
		newLen *= 2
	}
	if maxCap > 0 && newLen > uint64(maxCap) {
		newLen = uint64(maxCap)
	}
	next := &shardSlots{slots: make([]unsafe.Pointer, newLen)}
	if cur != nil {
		for i := range cur.slots {
			next.slots[i] = atomic.LoadPointer(&cur.slots[i])
		}
	}
	return next, nil
}
