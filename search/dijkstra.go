package search

import (
	"context"
	"errors"
	"reflect"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// reflectTypeOf is named so it can be inlined / monkey-patched in
// tests without dragging the reflect import into the public path.
func reflectTypeOf(v any) reflect.Type { return reflect.TypeOf(v) }

// Weight is the constraint accepted by weighted algorithms such as
// [Dijkstra]. It permits all built-in numeric types and their named
// derivatives. Comparisons rely on the standard ordering.
type Weight interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64
}

// ErrNegativeWeight is returned by algorithms that require non-negative
// edge weights (such as Dijkstra) when the input graph contains an
// edge with weight strictly less than the zero value of W.
var ErrNegativeWeight = errors.New("search: negative edge weight")

// ErrBufferTooSmall is returned by the *Into variants when any of the
// caller-provided scratch slices is shorter than c.MaxNodeID().
var ErrBufferTooSmall = errors.New("search: caller-provided buffer is too small")

// Distances is the result of a single-source shortest-path query.
// It exposes constant-time distance lookup and parent-chain path
// reconstruction.
//
// A Distances owns its arrays outright: no later query, and no pooled
// working storage, ever writes them (rmp #2871). It is immutable once
// returned and therefore safe for concurrent reads by any number of
// goroutines.
type Distances[W Weight] struct {
	dist   []W
	parent []graph.NodeID
	found  []bool
	src    graph.NodeID
}

// Source returns the source NodeID the distances are anchored to.
func (d *Distances[W]) Source() graph.NodeID { return d.src }

// Distance returns the cost of the shortest path from the source to
// node and true if node is reachable, or the zero value of W and
// false otherwise.
func (d *Distances[W]) Distance(node graph.NodeID) (W, bool) {
	id := uint64(node)
	if id >= uint64(len(d.found)) || !d.found[id] {
		var zero W
		return zero, false
	}
	return d.dist[id], true
}

// Path reconstructs the shortest path from the source to node by
// walking the parent chain. It returns nil when node is unreachable
// from the source, and a single-element slice {src} when node == src.
// The returned slice is freshly allocated; the caller owns it.
func (d *Distances[W]) Path(node graph.NodeID) []graph.NodeID {
	id := uint64(node)
	if id >= uint64(len(d.found)) || !d.found[id] {
		return nil
	}
	length := 1
	for cur := node; cur != d.src; {
		cur = d.parent[uint64(cur)]
		length++
	}
	out := make([]graph.NodeID, length)
	cur := node
	for i := length - 1; i > 0; i-- {
		out[i] = cur
		cur = d.parent[uint64(cur)]
	}
	out[0] = d.src
	return out
}

// dijkHeap is a min-heap of (node, dist) pairs used by [Dijkstra].
// Storing both fields inline avoids pointer chasing; the slice is
// reused across calls via [sync.Pool].
type dijkHeap[W Weight] struct {
	items []dijkItem[W]
}

type dijkItem[W Weight] struct {
	dist W
	node graph.NodeID
}

func (h *dijkHeap[W]) push(d W, n graph.NodeID) {
	h.items = append(h.items, dijkItem[W]{dist: d, node: n})
	i := len(h.items) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if h.items[parent].dist <= h.items[i].dist {
			break
		}
		h.items[parent], h.items[i] = h.items[i], h.items[parent]
		i = parent
	}
}

func (h *dijkHeap[W]) pop() dijkItem[W] {
	top := h.items[0]
	last := len(h.items) - 1
	h.items[0] = h.items[last]
	h.items = h.items[:last]
	if len(h.items) == 0 {
		return top
	}
	i := 0
	for {
		left := 2*i + 1
		right := 2*i + 2
		smallest := i
		if left < len(h.items) && h.items[left].dist < h.items[smallest].dist {
			smallest = left
		}
		if right < len(h.items) && h.items[right].dist < h.items[smallest].dist {
			smallest = right
		}
		if smallest == i {
			break
		}
		h.items[smallest], h.items[i] = h.items[i], h.items[smallest]
		i = smallest
	}
	return top
}

func (h *dijkHeap[W]) len() int { return len(h.items) }

// dijkstraState bundles the per-call working storage. A separate pool
// is kept per (W) instantiation by the generics machinery, so the
// pooled object is always of the correct concrete type.
//
// Ownership (rmp #2871). Between [acquireDijkstra] and [releaseDijkstra]
// the state is owned by exactly one query. [takeDistances] may hand the
// three arrays to the returned [Distances] and nil them here, so a released
// state never shares memory with a result. pooled marks a state that is in
// the pool; releasing a state twice panics instead of letting two later
// queries share one working set.
type dijkstraState[W Weight] struct {
	dist   []W
	parent []graph.NodeID
	found  []bool
	heap   dijkHeap[W]
	pooled bool
}

// Dijkstra computes single-source shortest paths in c starting at src
// over non-negative edge weights. It returns [ErrNegativeWeight]
// (without performing any traversal) when any weight in c is strictly
// less than the zero value of W. For floating-point Weight types it
// validates that no edge weight is NaN or +/-Inf and returns
// [ErrInvalidInput] otherwise; integer Weight types skip that pass.
//
// The implementation uses a classic binary-heap priority queue.
// Working storage is pooled across calls so steady-state workloads
// reach zero allocations per inner-loop iteration.
//
// Integer-Weight overflow precondition. The cumulative distance is
// accumulated in W's own arithmetic with no overflow guard on the hot
// path. For an integer Weight type the caller must ensure that the
// cumulative weight of the longest shortest path explored fits W;
// otherwise the addition wraps and the relaxation comparison yields a
// silently incorrect path. The NaN/+-Inf gate above covers only
// floating-point W. A development build with -tags gograph_debug adds
// an assertion to [BellmanFord] and [JohnsonAPSP] that panics on such a
// wraparound; the production hot loop carries no such check.
//
// For hot loops where the caller can amortise buffer allocation
// (e.g. Yen's k-shortest-paths), prefer the zero-allocation primitive
// [DijkstraInto].
func Dijkstra[W Weight](c *csr.CSR[W], src graph.NodeID) (*Distances[W], error) {
	defer metrics.Time("search.Dijkstra").Stop()
	res, err := DijkstraCtx(context.Background(), c, src)
	if err != nil {
		metrics.IncCounter("search.Dijkstra.errors", 1)
	}
	return res, err
}

// DijkstraCtx is the context-aware variant of [Dijkstra]. ctx.Err()
// is checked every 4096 heap pops; on cancellation it returns
// (nil, wrapped ctx.Err()).
func DijkstraCtx[W Weight](ctx context.Context, c *csr.CSR[W], src graph.NodeID) (*Distances[W], error) {
	defer metrics.Time("search.DijkstraCtx").Stop()
	if err := validateDijkstraWeights(c.WeightsSlice()); err != nil {
		metrics.IncCounter("search.DijkstraCtx.errors", 1)
		return nil, err
	}
	maxID := uint64(c.MaxNodeID())
	st := acquireDijkstra[W](maxID)
	defer releaseDijkstra(st)

	if err := dijkstraCore[W](ctx, c, src, st.dist[:maxID], st.parent[:maxID], st.found[:maxID], &st.heap); err != nil {
		metrics.IncCounter("search.DijkstraCtx.errors", 1)
		return nil, err
	}
	return takeDistances(st, src, maxID), nil
}

// DijkstraInto is the zero-allocation primitive behind [Dijkstra]. It
// writes single-source shortest-path results directly into the
// caller-provided dist, parent, and found slices, each of which must
// have length at least c.MaxNodeID(); otherwise it returns
// [ErrBufferTooSmall]. The slices are reset in-place before the
// traversal, so any previous contents are overwritten.
//
// On return, dist[i] holds the cost from src to node i when found[i]
// is true and parent[i] is the predecessor on the shortest path
// (with parent[src] = src by convention). When found[i] is false,
// dist[i] is the zero value of W and parent[i] is zero.
//
// The only heap allocation performed is the priority queue itself,
// which is obtained from a per-W [sync.Pool] and is therefore zero
// in the steady state.
//
// Concurrency: the caller's slices are written in-place; concurrent
// callers must supply separate buffers. The internal heap pool is
// safe for concurrent acquisition.
func DijkstraInto[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src graph.NodeID,
	dist []W,
	parent []graph.NodeID,
	found []bool,
) error {
	defer metrics.Time("search.DijkstraInto").Stop()
	maxID := uint64(c.MaxNodeID())
	if uint64(len(dist)) < maxID || uint64(len(parent)) < maxID || uint64(len(found)) < maxID {
		metrics.IncCounter("search.DijkstraInto.errors", 1)
		return ErrBufferTooSmall
	}
	if err := validateDijkstraWeights(c.WeightsSlice()); err != nil {
		metrics.IncCounter("search.DijkstraInto.errors", 1)
		return err
	}
	h := acquireDijkHeap[W](maxID)
	defer releaseDijkHeap(h)
	err := dijkstraCore[W](ctx, c, src, dist[:maxID], parent[:maxID], found[:maxID], h)
	if err != nil {
		metrics.IncCounter("search.DijkstraInto.errors", 1)
	}
	return err
}

// validateDijkstraWeights checks that c's weight column is admissible for
// a non-negative-weight shortest-path traversal: no NaN/+-Inf (float
// Weight types only; integer W short-circuits in O(1)) and no weight
// strictly below the zero value of W. It returns [ErrInvalidInput] or
// [ErrNegativeWeight] respectively, or nil. The scan is O(E); callers
// that issue many queries against the same immutable snapshot validate
// once (see [SSSP]) rather than per call (rmp #1516).
func validateDijkstraWeights[W Weight](weights []W) error {
	// Float Weight types: NaN / +/-Inf in an edge weight silently
	// drops every relaxation (cand<dist is always false against NaN).
	if anyFloatInvalid(weights) {
		return ErrInvalidInput
	}
	var zero W
	for _, w := range weights {
		if w < zero {
			return ErrNegativeWeight
		}
	}
	return nil
}

// dijkstraCore is the shared traversal body invoked by [DijkstraCtx],
// [DijkstraInto], and [SSSP.From]. It assumes the caller has already
// validated the weight column via [validateDijkstraWeights]; it performs
// no validation itself. Pre-conditions:
//   - len(dist), len(parent), len(found) all equal c.MaxNodeID();
//   - heap has been reset to empty.
//
// canonical Dijkstra: heap loop + relaxation
func dijkstraCore[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src graph.NodeID,
	dist []W,
	parent []graph.NodeID,
	found []bool,
	h *dijkHeap[W],
) error {
	weights := c.WeightsSlice()
	var zero W
	for i := range dist {
		dist[i] = zero
		parent[i] = 0
		found[i] = false
	}
	h.items = h.items[:0]

	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) {
		return nil
	}
	edges := c.EdgesSlice()

	found[uint64(src)] = true
	parent[uint64(src)] = src
	h.push(zero, src)

	popCount := 0
	for h.len() > 0 {
		if popCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		popCount++
		top := h.pop()
		if top.dist != dist[uint64(top.node)] && found[uint64(top.node)] {
			if top.dist > dist[uint64(top.node)] {
				continue
			}
		}
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := start; k < end; k++ {
			nb := edges[k]
			// weights is nil for a weightless-mode CSR (csr.BuildFromAdjList on a
			// Weightless adjlist, or csr.FromArrays with nil weights); treat the
			// absent column as the zero weight (#1776), matching FloydWarshall/Prim.
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := top.dist + w
			if !found[uint64(nb)] || cand < dist[uint64(nb)] {
				dist[uint64(nb)] = cand
				parent[uint64(nb)] = top.node
				found[uint64(nb)] = true
				h.push(cand, nb)
			}
		}
	}
	return nil
}

// dijkstraCoreWithWeights mirrors [dijkstraCore] but reads edge
// weights from a caller-provided slice instead of c.WeightsSlice(),
// so the caller can run Dijkstra over a reweighted view of the same
// CSR (Johnson's algorithm builds such a view after the Bellman-Ford
// pass).
//
// Pre-conditions:
//   - len(weights) >= len(c.EdgesSlice());
//   - every weights[k] is non-negative (i.e. >= W's zero value);
//   - len(dist), len(parent), len(found) all equal c.MaxNodeID();
//   - h has been reset to empty.
//
// Concurrency: identical to [dijkstraCore] — the caller's slices are
// written in place; concurrent callers must supply separate buffers.
//
// mirrors dijkstraCore body
func dijkstraCoreWithWeights[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	weights []W,
	src graph.NodeID,
	dist []W,
	parent []graph.NodeID,
	found []bool,
	h *dijkHeap[W],
) error {
	var zero W
	for i := range dist {
		dist[i] = zero
		parent[i] = 0
		found[i] = false
	}
	h.items = h.items[:0]

	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) {
		return nil
	}
	edges := c.EdgesSlice()

	found[uint64(src)] = true
	parent[uint64(src)] = src
	h.push(zero, src)

	popCount := 0
	for h.len() > 0 {
		if popCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		popCount++
		top := h.pop()
		if top.dist != dist[uint64(top.node)] && found[uint64(top.node)] {
			if top.dist > dist[uint64(top.node)] {
				continue
			}
		}
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := start; k < end; k++ {
			nb := edges[k]
			// weights nil for a weightless-mode CSR → zero weight (#1776).
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := top.dist + w
			// Debug builds (-tags gograph_debug) trap an integer
			// cumulative-distance overflow in Johnson's reweighted
			// inner Dijkstra here; a no-op otherwise. (The plain
			// dijkstraCore path is intentionally not instrumented; see
			// its godoc precondition.)
			assertNoRelaxOverflow(top.dist, w, cand)
			if !found[uint64(nb)] || cand < dist[uint64(nb)] {
				dist[uint64(nb)] = cand
				parent[uint64(nb)] = top.node
				found[uint64(nb)] = true
				h.push(cand, nb)
			}
		}
	}
	return nil
}

// reachedSpan returns one past the highest index of found that is set,
// or 0 when the traversal reached nothing. A single backwards scan over
// a []bool costs one iteration in the common case where the highest
// node id was reached, and at most len(found) byte comparisons when it
// was not — orders of magnitude cheaper than the three maxID-sized
// allocations it lets [takeDistances] shrink.
func reachedSpan(found []bool) uint64 {
	for i := len(found) - 1; i >= 0; i-- {
		if found[i] {
			return uint64(i) + 1
		}
	}
	return 0
}

// distancesHandoverTailDivisor bounds the unreached tail [takeDistances]
// accepts when it hands a query's working arrays to the result instead of
// copying them (rmp #2871): the handover happens when
// (capacity - reachedSpan) * distancesHandoverTailDivisor <= capacity, i.e.
// when at most 1/8 of the handed-over backing lies past the reached span.
// The value is the user's decision; it caps the memory a returned
// Distances may retain beyond what a copy would retain at 12.5%.
const distancesHandoverTailDivisor = 8

// takeDistances materialises a stable Distances value from the state of a
// finished query, decoupling the caller from the pool's lifecycle.
//
// The result covers only the span the traversal actually reached
// ([reachedSpan]), so a query that touches a small component of a large
// graph pays for its own reach instead of for the whole node space (rmp
// #2862). This is not observable through [Distances]: every accessor
// already treats an id at or beyond len(found) as unreached and returns the
// same (zero, false) / nil it returned for a false found[id], and a parent
// chain walked by [Distances.Path] only ever visits reached nodes, all of
// which lie inside the span.
//
// When the unreached tail of the state's arrays — capacity minus span — is
// at most 1/[distancesHandoverTailDivisor] of their capacity, the arrays
// themselves are handed to the result, resliced to the span, and the
// state's references are cleared (rmp #2871): one working set per query
// instead of a pooled one plus its copy, and no copy. The result then
// retains at most 1/8 more bytes than a copy would. The tolerance exists
// because a Mapper-built CSR shards its NodeIDs, so MaxNodeID is padded
// past the highest reachable id and an exact-fit rule would never hand
// over. Otherwise the reached span is copied, because handing over a
// mostly-unreached backing would retain far more memory than the result
// needs. Either way the returned Distances shares no memory with the
// state, which goes back to the pool.
func takeDistances[W Weight](st *dijkstraState[W], src graph.NodeID, maxID uint64) *Distances[W] {
	out := &Distances[W]{
		src: src,
	}
	n := reachedSpan(st.found[:maxID])
	if c := uint64(cap(st.found)); c == uint64(cap(st.dist)) && c == uint64(cap(st.parent)) &&
		(c-n)*distancesHandoverTailDivisor <= c {
		out.dist, out.parent, out.found = st.dist[:n], st.parent[:n], st.found[:n]
		st.dist, st.parent, st.found = nil, nil, nil
		return out
	}
	out.dist = make([]W, n)
	copy(out.dist, st.dist[:n])
	out.parent = make([]graph.NodeID, n)
	copy(out.parent, st.parent[:n])
	out.found = make([]bool, n)
	copy(out.found, st.found[:n])
	return out
}

func acquireDijkstra[W Weight](maxID uint64) *dijkstraState[W] {
	metrics.IncCounter("search.pool.dijkstra.get", 1)
	st, _ := dijkstraPool[W]().Get().(*dijkstraState[W])
	if st == nil {
		st = &dijkstraState[W]{}
	}
	st.pooled = false
	if uint64(cap(st.dist)) < maxID {
		st.dist = make([]W, maxID)
		st.parent = make([]graph.NodeID, maxID)
		st.found = make([]bool, maxID)
	} else {
		st.dist = st.dist[:maxID]
		st.parent = st.parent[:maxID]
		st.found = st.found[:maxID]
	}
	// Give a freshly acquired state a heap backing sized to the node
	// count up front. A pooled state is dropped whenever the GC clears
	// the sync.Pool, and the replacement starts with cap==0; without a
	// hint the first traversal grows the backing through a doubling
	// chain, and that reallocation is charged to the timed call (the
	// 5th alloc/op in Dijkstra_Large, #1820). One right-sized make keeps
	// the guard-band at 4 allocs/op independent of GC timing and lowers
	// per-op bytes, without changing traversal semantics. Denser graphs
	// whose live heap exceeds maxID grow once more via append (rare) and
	// retain the larger backing thereafter — maxID is a hint, not a bound.
	//
	// The test is on capacity rather than on emptiness (rmp #2862): a
	// pooled state carrying a backing sized for an earlier, smaller graph
	// is not empty, so the emptiness form left it to climb to maxID
	// through the doubling chain it exists to avoid. Sizing from the
	// pooled state covers both the GC-cleared and the too-small case, and
	// never shrinks a backing that grew past maxID.
	if uint64(cap(st.heap.items)) < maxID {
		st.heap.items = make([]dijkItem[W], 0, maxID)
	}
	st.heap.items = st.heap.items[:0]
	return st
}

// releaseDijkstra returns st to its pool. Releasing a state that is
// already in the pool is a programmer error that would let two later
// queries share one working set and silently corrupt both; it panics
// instead (rmp #2871).
func releaseDijkstra[W Weight](st *dijkstraState[W]) {
	if st.pooled {
		panic("search: dijkstraState released twice")
	}
	st.pooled = true
	metrics.IncCounter("search.pool.dijkstra.put", 1)
	dijkstraPool[W]().Put(st)
}

// Per-base-type pools for [dijkstraState]. The Weight interface
// admits the thirteen built-in numeric base types plus any defined
// type whose underlying type is one of them; the type switch in
// [dijkstraPool] dispatches to the corresponding package-level pool
// in <5ns, with a reflection-keyed fallback for defined types.
//
// Per-W pool registry; immutable after init.
var (
	dijkstraPoolInt     = &sync.Pool{New: func() any { return &dijkstraState[int]{} }}
	dijkstraPoolInt8    = &sync.Pool{New: func() any { return &dijkstraState[int8]{} }}
	dijkstraPoolInt16   = &sync.Pool{New: func() any { return &dijkstraState[int16]{} }}
	dijkstraPoolInt32   = &sync.Pool{New: func() any { return &dijkstraState[int32]{} }}
	dijkstraPoolInt64   = &sync.Pool{New: func() any { return &dijkstraState[int64]{} }}
	dijkstraPoolUint    = &sync.Pool{New: func() any { return &dijkstraState[uint]{} }}
	dijkstraPoolUint8   = &sync.Pool{New: func() any { return &dijkstraState[uint8]{} }}
	dijkstraPoolUint16  = &sync.Pool{New: func() any { return &dijkstraState[uint16]{} }}
	dijkstraPoolUint32  = &sync.Pool{New: func() any { return &dijkstraState[uint32]{} }}
	dijkstraPoolUint64  = &sync.Pool{New: func() any { return &dijkstraState[uint64]{} }}
	dijkstraPoolUintptr = &sync.Pool{New: func() any { return &dijkstraState[uintptr]{} }}
	dijkstraPoolFloat32 = &sync.Pool{New: func() any { return &dijkstraState[float32]{} }}
	dijkstraPoolFloat64 = &sync.Pool{New: func() any { return &dijkstraState[float64]{} }}
)

// dijkstraPoolsByType holds the per-W [sync.Pool] for [dijkstraState]
// objects when W is a defined type whose underlying type matches one
// of the base Weight types. Used only as a fallback; the base-type
// cases dispatch through [dijkstraPool]'s type switch first.
//
// Fallback registry; one entry per defined Weight type.
var dijkstraPools sync.Map

// dijkstraPool returns the [sync.Pool] of [dijkstraState] values for
// the type parameter W. The fast path is an inlined type switch over
// the thirteen built-in Weight base types; defined Weight types
// (e.g. type Distance int64) fall through to a reflect-keyed
// sync.Map registry.
func dijkstraPool[W Weight]() *sync.Pool {
	var zero W
	switch any(zero).(type) {
	case int:
		return dijkstraPoolInt
	case int8:
		return dijkstraPoolInt8
	case int16:
		return dijkstraPoolInt16
	case int32:
		return dijkstraPoolInt32
	case int64:
		return dijkstraPoolInt64
	case uint:
		return dijkstraPoolUint
	case uint8:
		return dijkstraPoolUint8
	case uint16:
		return dijkstraPoolUint16
	case uint32:
		return dijkstraPoolUint32
	case uint64:
		return dijkstraPoolUint64
	case uintptr:
		return dijkstraPoolUintptr
	case float32:
		return dijkstraPoolFloat32
	case float64:
		return dijkstraPoolFloat64
	}
	return dijkstraPoolReflect[W]()
}

func dijkstraPoolReflect[W Weight]() *sync.Pool {
	var zero W
	key := reflectTypeOf(zero)
	if v, ok := dijkstraPools.Load(key); ok {
		return v.(*sync.Pool) //nolint:forcetypeassert // dijkstraPools is an unexported package-level sync.Map storing only *sync.Pool, keyed by reflect type
	}
	p := &sync.Pool{New: func() any { return &dijkstraState[W]{} }}
	actual, _ := dijkstraPools.LoadOrStore(key, p)
	return actual.(*sync.Pool) //nolint:forcetypeassert // LoadOrStore returns the value already in dijkstraPools, which only ever stores *sync.Pool
}

// Per-base-type pools for the heap-only acquire used by [DijkstraInto]
// and other *Into entrypoints; mirror layout of the dijkstraState
// pools above.
//
// Per-W heap pool registry; immutable after init.
var (
	dijkHeapPoolInt     = &sync.Pool{New: func() any { return &dijkHeap[int]{} }}
	dijkHeapPoolInt8    = &sync.Pool{New: func() any { return &dijkHeap[int8]{} }}
	dijkHeapPoolInt16   = &sync.Pool{New: func() any { return &dijkHeap[int16]{} }}
	dijkHeapPoolInt32   = &sync.Pool{New: func() any { return &dijkHeap[int32]{} }}
	dijkHeapPoolInt64   = &sync.Pool{New: func() any { return &dijkHeap[int64]{} }}
	dijkHeapPoolUint    = &sync.Pool{New: func() any { return &dijkHeap[uint]{} }}
	dijkHeapPoolUint8   = &sync.Pool{New: func() any { return &dijkHeap[uint8]{} }}
	dijkHeapPoolUint16  = &sync.Pool{New: func() any { return &dijkHeap[uint16]{} }}
	dijkHeapPoolUint32  = &sync.Pool{New: func() any { return &dijkHeap[uint32]{} }}
	dijkHeapPoolUint64  = &sync.Pool{New: func() any { return &dijkHeap[uint64]{} }}
	dijkHeapPoolUintptr = &sync.Pool{New: func() any { return &dijkHeap[uintptr]{} }}
	dijkHeapPoolFloat32 = &sync.Pool{New: func() any { return &dijkHeap[float32]{} }}
	dijkHeapPoolFloat64 = &sync.Pool{New: func() any { return &dijkHeap[float64]{} }}
)

// Fallback heap-pool registry.
var dijkHeapPools sync.Map

func dijkHeapPool[W Weight]() *sync.Pool {
	var zero W
	switch any(zero).(type) {
	case int:
		return dijkHeapPoolInt
	case int8:
		return dijkHeapPoolInt8
	case int16:
		return dijkHeapPoolInt16
	case int32:
		return dijkHeapPoolInt32
	case int64:
		return dijkHeapPoolInt64
	case uint:
		return dijkHeapPoolUint
	case uint8:
		return dijkHeapPoolUint8
	case uint16:
		return dijkHeapPoolUint16
	case uint32:
		return dijkHeapPoolUint32
	case uint64:
		return dijkHeapPoolUint64
	case uintptr:
		return dijkHeapPoolUintptr
	case float32:
		return dijkHeapPoolFloat32
	case float64:
		return dijkHeapPoolFloat64
	}
	return dijkHeapPoolReflect[W]()
}

func dijkHeapPoolReflect[W Weight]() *sync.Pool {
	var zero W
	key := reflectTypeOf(zero)
	if v, ok := dijkHeapPools.Load(key); ok {
		return v.(*sync.Pool) //nolint:forcetypeassert // dijkHeapPools is an unexported package-level sync.Map storing only *sync.Pool, keyed by reflect type
	}
	p := &sync.Pool{New: func() any { return &dijkHeap[W]{} }}
	actual, _ := dijkHeapPools.LoadOrStore(key, p)
	return actual.(*sync.Pool) //nolint:forcetypeassert // LoadOrStore returns the value already in dijkHeapPools, which only ever stores *sync.Pool
}

// acquireDijkHeap returns a reset [dijkHeap] whose backing holds at
// least sizeHint items. sizeHint is a hint, not a bound: a traversal
// that pushes more than sizeHint items still grows by append and retains
// the larger backing thereafter.
//
// The hint exists because the pool's own New returns a zero-capacity
// heap, and sync.Pool drops its contents on GC — so under a high
// allocation rate the *Into entrypoints were climbing from capacity 0 to
// the node count through a doubling chain on most calls, and the chain
// costs several times the right-sized allocation it replaces (rmp
// #2862). Callers pass c.MaxNodeID().
func acquireDijkHeap[W Weight](sizeHint uint64) *dijkHeap[W] {
	h, _ := dijkHeapPool[W]().Get().(*dijkHeap[W])
	if h == nil {
		h = &dijkHeap[W]{}
	}
	if uint64(cap(h.items)) < sizeHint {
		h.items = make([]dijkItem[W], 0, sizeHint)
	}
	h.items = h.items[:0]
	return h
}

func releaseDijkHeap[W Weight](h *dijkHeap[W]) {
	dijkHeapPool[W]().Put(h)
}

// DijkstraSource is [DijkstraCtx] over an [AdjacencySource]: single-source
// shortest paths over s's out-arcs from src. A src that s does not hold
// reaches nothing (an empty result).
//
// Weights are checked as they are relaxed rather than in a whole-column
// pre-scan (a source has no column): the first NaN or ±Inf weight met returns
// [ErrInvalidInput], the first negative one [ErrNegativeWeight]; an
// inadmissible weight the search never reaches is not reported. The
// integer-overflow precondition of [Dijkstra] applies unchanged.
//
// The distance map and the heap are charged to budget before they grow; a
// refusal returns an error wrapping memtrack.ErrPoolExhausted. The heap's
// reservation is released on return; the map's is handed to the result,
// which holds it until [SourceDistances.Release]. On error everything is
// released. A nil budget returns [ErrNoBudget]. ctx is checked every 4096 heap
// pops and bounds the reads.
//
// Concurrency: DijkstraSource owns s for its duration; the result is
// immutable.
func DijkstraSource[W Weight](ctx context.Context, s AdjacencySource[W], src graph.NodeID, budget *memtrack.Account) (*SourceDistances[W], error) {
	defer metrics.Time("search.DijkstraSource").Stop()
	r, err := newDijkSourceRun(s, budget)
	if err != nil {
		return nil, err
	}
	defer r.release()
	ok, err := s.Has(ctx, src)
	if err == nil && ok {
		err = r.run(ctx, src, src, false, nil, nil)
	}
	if err != nil {
		metrics.IncCounter("search.DijkstraSource.errors", 1)
		return nil, err
	}
	return newSourceDistances(src, r.m, &r.mb), nil
}

// dijkSourceRun is the reusable state of a Dijkstra over an
// [AdjacencySource]: the distance map and the heap, each with its own budget
// so the map's reservation can be handed to a result while the heap's is
// released. Yen's algorithm reruns it once per spur, clearing but keeping both.
type dijkSourceRun[W Weight] struct {
	s      AdjacencySource[W]
	m      map[graph.NodeID]srcEntry[W]
	h      dijkHeap[W]
	mb, hb stateBudget
	peakM  int
	peakH  int
	unitM  int64
	unitH  int64
}

func newDijkSourceRun[W Weight](s AdjacencySource[W], budget *memtrack.Account) (*dijkSourceRun[W], error) {
	mb, err := newStateBudget(budget)
	if err != nil {
		return nil, err
	}
	return &dijkSourceRun[W]{
		s:     s,
		m:     make(map[graph.NodeID]srcEntry[W]),
		mb:    mb,
		hb:    stateBudget{acct: budget},
		unitM: mapUnit[srcEntry[W]](),
		unitH: sliceUnit[dijkItem[W]](),
	}, nil
}

// release returns both reservations; after a hand-over to a result the map's
// is already empty.
func (r *dijkSourceRun[W]) release() {
	r.mb.release()
	r.hb.release()
}

// push records nb at dist cand with predecessor from and queues it, charging
// a new map entry and the heap growth first.
func (r *dijkSourceRun[W]) push(nb, from graph.NodeID, cand W, e srcEntry[W], known bool) error {
	if !known {
		if err := r.mb.admit(len(r.m)+1, &r.peakM, r.unitM); err != nil {
			return err
		}
	}
	if err := r.hb.admit(len(r.h.items)+1, &r.peakH, r.unitH); err != nil {
		return err
	}
	e.dist, e.parent = cand, from
	r.m[nb] = e
	r.h.push(cand, nb)
	return nil
}

// run computes shortest paths from src. With stopAtDst it stops when dst is
// popped (point-to-point). Arcs in banned and arcs into excluded nodes are
// skipped (Yen's spur search); both may be nil. Each node is expanded once, at
// its first pop: with non-negative weights that pop carries its final
// distance, so this settles exactly what [dijkstraCore]'s stale-entry test
// settles.
func (r *dijkSourceRun[W]) run(ctx context.Context, src, dst graph.NodeID, stopAtDst bool,
	banned map[edgeKey]struct{}, excluded map[graph.NodeID]struct{}) error {
	clear(r.m)
	r.h.items = r.h.items[:0]
	var zero W
	if err := r.push(src, src, zero, srcEntry[W]{}, false); err != nil {
		return err
	}
	for pops := 0; r.h.len() > 0; pops++ {
		if pops&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		top := r.h.pop()
		if stopAtDst && top.node == dst {
			return nil
		}
		e := r.m[top.node]
		if e.done {
			continue
		}
		e.done = true
		r.m[top.node] = e
		var err error
		for a := range (nodeArcs[W]{s: r.s, ctx: ctx, node: top.node}).each {
			if banned != nil {
				if _, skip := banned[edgeKey{from: top.node, to: a.To}]; skip {
					continue
				}
			}
			if excluded != nil {
				if _, skip := excluded[a.To]; skip {
					continue
				}
			}
			if err = checkArcWeight(a.Weight); err != nil {
				break
			}
			cand := top.dist + a.Weight
			nbE, known := r.m[a.To]
			if !known || cand < nbE.dist {
				if err = r.push(a.To, top.node, cand, nbE, known); err != nil {
					break
				}
			}
		}
		if err == nil {
			err = r.s.Err()
		}
		if err != nil {
			return err
		}
	}
	return nil
}
