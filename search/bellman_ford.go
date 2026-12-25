package search

import (
	"context"
	"errors"
	"sync"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrNegativeCycle is returned by [BellmanFord] when the input graph
// contains a negative cycle reachable from the source. In that case
// shortest-path distances are not defined.
var ErrNegativeCycle = errors.New("search: negative cycle reachable from source")

// BellmanFord computes single-source shortest paths in c starting at
// src. Unlike [Dijkstra], it accepts edges with negative weights and
// detects negative cycles reachable from the source, returning
// [ErrNegativeCycle] in that case.
//
// The algorithm is SPFA (Shortest Path Faster Algorithm), not the textbook
// full-edge-sweep variant: it orders its deque SLF (Smallest Label First)
// until some node has been queued more than V times, then switches once to
// FIFO order for the rest of the run. See [bellmanFordCore] for the
// worklist-driven relaxation and negative-cycle detection this entails.
// Worst-case complexity is O(V*E), matching textbook Bellman-Ford, but SPFA
// typically revisits far fewer nodes on graphs without adversarial structure.
//
// The implementation reuses the [Distances] result type and the
// per-W pooled state of [Dijkstra]; the SPFA deque, queued flags and queue
// counts come from a package-level pool, so the run is zero-alloc in the
// steady state.
//
// Input contract. For floating-point Weight types the routine
// validates that no edge weight is NaN or +/-Inf and returns
// [ErrInvalidInput] otherwise; integer Weight types skip the
// validation pass entirely.
//
// Integer-Weight overflow precondition. The cumulative distance is
// accumulated in W's own arithmetic with no overflow guard on the hot
// path. For an integer Weight type the caller must ensure that the
// cumulative weight of the longest path relaxed fits W; otherwise the
// addition wraps and the relaxation (and negative-cycle detection)
// compares wrapped values, yielding a silently incorrect result. The
// NaN/+-Inf gate covers only floating-point W. A development build with
// -tags gograph_debug adds an assertion to the relaxation loop that
// panics on such a wraparound; the production hot loop carries no such
// check.
//
// For hot loops where the caller can amortise buffer allocation,
// prefer the zero-allocation primitive [BellmanFordInto].
func BellmanFord[W Weight](c *csr.CSR[W], src graph.NodeID) (*Distances[W], error) {
	defer metrics.Time("search.BellmanFord").Stop()
	res, err := BellmanFordCtx(context.Background(), c, src)
	if err != nil {
		metrics.IncCounter("search.BellmanFord.errors", 1)
	}
	return res, err
}

// BellmanFordCtx is the context-aware variant of [BellmanFord].
// ctx.Err() is checked on entry to the SPFA relaxation loop and every
// 4096 dequeues thereafter; on cancellation returns (nil, the raw
// ctx.Err()).
func BellmanFordCtx[W Weight](ctx context.Context, c *csr.CSR[W], src graph.NodeID) (*Distances[W], error) {
	defer metrics.Time("search.BellmanFordCtx").Stop()
	maxID := uint64(c.MaxNodeID())
	st := acquireDijkstra[W](maxID)
	defer releaseDijkstra(st)

	if err := bellmanFordCore[W](ctx, c, src, st.dist[:maxID], st.parent[:maxID], st.found[:maxID]); err != nil {
		metrics.IncCounter("search.BellmanFordCtx.errors", 1)
		return nil, err
	}
	return takeDistances(st, src, maxID), nil
}

// BellmanFordInto is the zero-allocation primitive behind [BellmanFord].
// It writes single-source shortest-path results directly into the
// caller-provided slices, each of which must have length at least
// c.MaxNodeID(); otherwise it returns [ErrBufferTooSmall]. The slices
// are reset in-place before the traversal.
//
// Concurrency: the caller's slices are written in-place; concurrent
// callers must supply separate buffers.
func BellmanFordInto[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src graph.NodeID,
	dist []W,
	parent []graph.NodeID,
	found []bool,
) error {
	defer metrics.Time("search.BellmanFordInto").Stop()
	maxID := uint64(c.MaxNodeID())
	if uint64(len(dist)) < maxID || uint64(len(parent)) < maxID || uint64(len(found)) < maxID {
		metrics.IncCounter("search.BellmanFordInto.errors", 1)
		return ErrBufferTooSmall
	}
	err := bellmanFordCore[W](ctx, c, src, dist[:maxID], parent[:maxID], found[:maxID])
	if err != nil {
		metrics.IncCounter("search.BellmanFordInto.errors", 1)
	}
	return err
}

// bellmanFordCore is the shared algorithm body invoked by both
// [BellmanFordCtx] and [BellmanFordInto]. Pre-conditions:
//   - len(dist), len(parent), len(found) all equal c.MaxNodeID().
//
// The implementation is SPFA (Shortest Path Faster Algorithm): a
// worklist-driven relaxation that only revisits nodes whose tentative
// distance has changed, instead of the V-1 full-edge sweeps of
// textbook Bellman-Ford. The queue-based technique traces to Moore
// 1959 ("The Shortest Path Through a Maze"); Duan 1994 (Journal of
// Southwest Jiaotong University) independently rediscovered it and
// gave it the SPFA name. SLF (Smallest Label First) deque ordering
// (Bertsekas 1993, "A Simple and Fast Label Correcting Algorithm for
// Shortest Paths") pushes nodes with smaller tentative distance to
// the front of the queue, which usually relaxes their downstream
// once instead of multiple times.
//
// SLF has no polynomial bound on how often one node is queued (Bertsekas
// 1993 p. 705: worse than O(V*E); Chen and Powell 1997: exponential), so a
// per-node queue count above V does not prove a negative cycle under SLF:
// a 5-node DAG queues one node 6 times (rmp #3634). The count therefore
// only switches the deque, once, to FIFO order and restarts the counts (1
// for each queued node, 0 otherwise). Under FIFO each node is queued at
// most once per pass and, without a negative cycle, labels are exact after
// at most V-1 passes (Cherkassky and Goldberg 1999, Lemma 2), so a second
// count above V proves a reachable negative cycle and yields
// [ErrNegativeCycle]. The run costs O(V*E) at worst: at most V queue
// entries per node before the switch and at most V passes after it.
//
// Postconditions identical to [DijkstraInto].
func bellmanFordCore[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src graph.NodeID,
	dist []W,
	parent []graph.NodeID,
	found []bool,
) error {
	maxID := uint64(c.MaxNodeID())
	// Float Weight types: NaN / +/-Inf in an edge weight silently
	// drops every relaxation through it (cand<dist is always false
	// against NaN). Fail fast at the public boundary.
	if anyFloatInvalid(c.WeightsSlice()) {
		return ErrInvalidInput
	}
	var zero W
	for i := range dist {
		dist[i] = zero
		parent[i] = 0
		found[i] = false
	}

	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) {
		return nil
	}

	found[uint64(src)] = true
	parent[uint64(src)] = src

	edges := c.EdgesSlice()
	weights := c.WeightsSlice()

	// SPFA with SLF on a circular deque. The buffer holds at most
	// maxID elements at any time (each NodeID can appear once);
	// power-of-two sizing lets the modular index arithmetic compile
	// to a bit-mask.
	bufSize := 1
	for bufSize < int(maxID)+1 {
		bufSize <<= 1
	}
	if bufSize < 8 {
		bufSize = 8
	}
	sc := acquireSPFAScratch(bufSize, maxID)
	defer spfaScratchPool.Put(sc)
	dq, inQueue, relaxes := sc.dq, sc.inQueue, sc.relaxes
	mask := bufSize - 1
	head := 0
	tail := 0
	dq[tail] = src
	tail = (tail + 1) & mask
	inQueue[uint64(src)] = true
	relaxes[uint64(src)] = 1
	fifo := false // set once, on the first queue-count overflow
	yieldCtr := 0
	for head != tail {
		// Check the stride mask BEFORE incrementing, so the poll lands on
		// iteration 0 and cancellation is honoured on a deque that drains
		// in fewer than 4096 dequeues. The reverse order left every graph
		// below the stride unable to honour cancellation at all (rmp
		// #2593); the check-then-increment idiom matches dijkstra.go and
		// prim.go.
		if yieldCtr&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		yieldCtr++
		v := dq[head]
		head = (head + 1) & mask
		inQueue[uint64(v)] = false
		dv := dist[uint64(v)]
		start := verts[uint64(v)]
		end := verts[uint64(v)+1]
		for k := start; k < end; k++ {
			nb := uint64(edges[k])
			// weights nil for a weightless-mode CSR → zero weight (#1776).
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := dv + w
			// Debug builds (-tags gograph_debug) trap an integer
			// cumulative-distance overflow here; a no-op otherwise.
			assertNoRelaxOverflow(dv, w, cand)
			if !found[nb] || cand < dist[nb] {
				dist[nb] = cand
				parent[nb] = v
				found[nb] = true
				if !inQueue[nb] {
					relaxes[nb]++
					if uint64(relaxes[nb]) > maxID {
						if fifo {
							return ErrNegativeCycle
						}
						// First overflow: no proof under SLF. Switch to
						// FIFO and restart the pass count from here.
						fifo = true
						for i, q := range inQueue {
							relaxes[i] = 0
							if q {
								relaxes[i] = 1
							}
						}
						relaxes[nb] = 1
					}
					// SLF (Smallest Label First): when the new tentative
					// distance is smaller than the front element's,
					// push to the front so the cheapest is dequeued
					// next. Otherwise push to the back. FIFO mode always
					// pushes to the back.
					if !fifo && head != tail && cand < dist[uint64(dq[head])] {
						head = (head - 1) & mask
						dq[head] = graph.NodeID(nb)
					} else {
						dq[tail] = graph.NodeID(nb)
						tail = (tail + 1) & mask
					}
					inQueue[nb] = true
				}
			}
		}
	}
	return nil
}

// spfaScratch is the working storage of one [bellmanFordCore] run: the SLF
// deque (a power-of-two ring), the queued flags and the per-node queue counts.
// It holds no logical state between runs and does not depend on W, so one
// pool serves every instantiation.
type spfaScratch struct {
	dq      []graph.NodeID
	inQueue []bool
	relaxes []uint32
}

// spfaScratchPool recycles [spfaScratch] values across [bellmanFordCore]
// runs, so [BellmanFordInto] allocates nothing in the steady state (rmp
// #3754). Package-level pools of ephemeral buffers are allowed (CLAUDE.md).
var spfaScratchPool = sync.Pool{New: func() any { return new(spfaScratch) }}

// acquireSPFAScratch returns a pooled scratch whose deque holds bufSize slots
// and whose inQueue and relaxes hold maxID zeroed entries; the backings grow
// only when a larger graph needs them. The caller returns it to
// spfaScratchPool.
func acquireSPFAScratch(bufSize int, maxID uint64) *spfaScratch {
	sc, ok := spfaScratchPool.Get().(*spfaScratch)
	if !ok {
		sc = new(spfaScratch)
	}
	if cap(sc.dq) < bufSize {
		sc.dq = make([]graph.NodeID, bufSize)
	}
	sc.dq = sc.dq[:bufSize]
	if uint64(cap(sc.inQueue)) < maxID {
		sc.inQueue = make([]bool, maxID)
		sc.relaxes = make([]uint32, maxID)
	}
	// A run that ended early (cancellation, negative cycle) leaves flags and
	// counts set: clear both, as make did.
	sc.inQueue = sc.inQueue[:maxID]
	sc.relaxes = sc.relaxes[:maxID]
	clear(sc.inQueue)
	clear(sc.relaxes)
	return sc
}

// BellmanFordSource is [BellmanFordCtx] over an [AdjacencySource]: SPFA over
// s's out-arcs from src, accepting negative weights and returning
// [ErrNegativeCycle] when a negative cycle is reachable from src. A src that s
// does not hold reaches nothing (an empty result).
//
// The deque is ordered SLF until some node has been queued more times than the
// number of nodes reached so far, then FIFO for the rest of the run, as in
// [BellmanFordCtx]; the worst case is O(V*E) over the V reachable nodes and E
// arcs among them. Because the reached count can still grow, a queue count
// above it in FIFO mode does not by itself prove a negative cycle: it is
// confirmed by walking the parent pointers, which close a cycle exactly when
// the graph of parent pointers holds one, and every such cycle is negative
// (Cherkassky and Goldberg 1999, Lemma 3). Weights are checked as they are
// relaxed: the first
// NaN or ±Inf weight met returns [ErrInvalidInput]. The integer-overflow
// precondition of [BellmanFord] applies unchanged.
//
// The distance map and the deque are charged to budget before they grow; a
// refusal returns an error wrapping memtrack.ErrPoolExhausted. The deque's
// reservation is released on return; the map's is handed to the result,
// which holds it until [SourceDistances.Release]. On error everything is
// released. A nil budget returns [ErrNoBudget]. ctx is checked every 4096
// dequeues and bounds the reads.
//
// Concurrency: BellmanFordSource owns s for its duration; the result is
// immutable.
func BellmanFordSource[W Weight](ctx context.Context, s AdjacencySource[W], src graph.NodeID, budget *memtrack.Account) (*SourceDistances[W], error) {
	defer metrics.Time("search.BellmanFordSource").Stop()
	mb, err := newStateBudget(budget)
	if err != nil {
		return nil, err
	}
	defer mb.release()
	qb := stateBudget{acct: budget}
	defer qb.release()
	m := make(map[graph.NodeID]srcEntry[W])
	if err := bellmanFordSourceCore(ctx, s, src, m, &mb, &qb); err != nil {
		metrics.IncCounter("search.BellmanFordSource.errors", 1)
		return nil, err
	}
	return newSourceDistances(src, m, &mb), nil
}

// nodeRing is a growable circular deque of node ids, charged to its budget
// before it grows.
type nodeRing struct {
	buf  []graph.NodeID // length a power of two, or 0
	head int
	n    int
}

// grow doubles the ring (minimum 8 slots), charging the new backing first.
func (q *nodeRing) grow(b *stateBudget) error {
	size := max(2*len(q.buf), 8)
	if err := b.charge(int64(size) * int64(unsafe.Sizeof(graph.NodeID(0)))); err != nil {
		return err
	}
	nb := make([]graph.NodeID, size)
	for i := range q.n {
		nb[i] = q.buf[(q.head+i)&(len(q.buf)-1)]
	}
	b.uncharge(int64(len(q.buf)) * int64(unsafe.Sizeof(graph.NodeID(0))))
	q.buf, q.head = nb, 0
	return nil
}

func (q *nodeRing) pushBack(b *stateBudget, v graph.NodeID) error {
	if q.n == len(q.buf) {
		if err := q.grow(b); err != nil {
			return err
		}
	}
	q.buf[(q.head+q.n)&(len(q.buf)-1)] = v
	q.n++
	return nil
}

func (q *nodeRing) pushFront(b *stateBudget, v graph.NodeID) error {
	if q.n == len(q.buf) {
		if err := q.grow(b); err != nil {
			return err
		}
	}
	q.head = (q.head - 1) & (len(q.buf) - 1)
	q.buf[q.head] = v
	q.n++
	return nil
}

func (q *nodeRing) front() graph.NodeID { return q.buf[q.head] }

func (q *nodeRing) popFront() graph.NodeID {
	v := q.buf[q.head]
	q.head = (q.head + 1) & (len(q.buf) - 1)
	q.n--
	return v
}

// bellmanFordSourceCore is the SPFA body of [BellmanFordSource]: srcEntry.done
// marks a queued node and srcEntry.count its queue count since the start of the
// run, or, in FIFO mode, since the switch or the last parent walk on that node.
func bellmanFordSourceCore[W Weight](ctx context.Context, s AdjacencySource[W], src graph.NodeID,
	m map[graph.NodeID]srcEntry[W], mb, qb *stateBudget) error {
	ok, err := s.Has(ctx, src)
	if err != nil || !ok {
		return err
	}
	unitM := mapUnit[srcEntry[W]]()
	if err := mb.charge(unitM); err != nil {
		return err
	}
	m[src] = srcEntry[W]{parent: src, done: true, count: 1}
	var q nodeRing
	if err := q.pushBack(qb, src); err != nil {
		return err
	}
	fifo := false // set once, on the first queue-count overflow
	for deq := 0; q.n > 0; deq++ {
		if deq&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		v := q.popFront()
		ev := m[v]
		ev.done = false
		m[v] = ev
		dv := ev.dist
		var err error
		for a := range (nodeArcs[W]{s: s, ctx: ctx, node: v}).each {
			w := a.Weight
			if floatInvalid(w) {
				err = ErrInvalidInput
				break
			}
			cand := dv + w
			assertNoRelaxOverflow(dv, w, cand)
			e, known := m[a.To]
			if known && cand >= e.dist {
				continue
			}
			if !known {
				if err = mb.charge(unitM); err != nil {
					break
				}
			}
			e.dist, e.parent = cand, v
			if !e.done {
				e.count++
				reached := len(m)
				if !known {
					reached++ // a.To is being reached now
				}
				if int(e.count) > reached {
					if fifo {
						// reached may still grow, so it is no proven pass
						// bound: confirm with the parent pointers.
						m[a.To] = e
						if parentCycle(m, a.To, src) {
							err = ErrNegativeCycle
							break
						}
						e.count = 1
					} else {
						// First overflow: no proof under SLF. Switch to FIFO
						// and restart the counts (a.To is not yet queued).
						fifo = true
						for k, x := range m {
							c := uint32(0)
							if x.done {
								c = 1
							}
							if x.count != c {
								x.count = c
								m[k] = x
							}
						}
						e.count = 1
					}
				}
				// SLF: a label smaller than the front's goes to the front.
				// FIFO mode always pushes to the back.
				if !fifo && q.n > 0 && cand < m[q.front()].dist {
					err = q.pushFront(qb, a.To)
				} else {
					err = q.pushBack(qb, a.To)
				}
				if err != nil {
					break
				}
				e.done = true
			}
			m[a.To] = e
		}
		if err == nil {
			err = s.Err()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// parentCycle reports whether the parent pointers of m, followed from x, close
// a cycle before reaching the source: at most len(m) steps, since a chain that
// reaches src visits each reached node once. The source is reached only when x
// is src and its label is still 0: a negative cycle through src lowers its
// label and keeps its parent pointer on the cycle, and a negative self-loop on
// src leaves m[src].parent == src, so testing m[src].parent == src would loop.
func parentCycle[W Weight](m map[graph.NodeID]srcEntry[W], x, src graph.NodeID) bool {
	var zero W
	for range len(m) + 1 {
		e := m[x]
		if x == src && e.dist == zero {
			return false
		}
		x = e.parent
	}
	return true
}
