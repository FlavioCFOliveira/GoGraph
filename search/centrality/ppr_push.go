package centrality

import (
	"context"
	"fmt"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// PPRPushOptions controls [PersonalisedPushPageRank].
//
// It holds only scalars and is taken by value, so [PersonalisedPushPageRankCtx]
// applies its defaults to its own copy and never writes the caller's.
// Concurrency: one PPRPushOptions may configure any number of concurrent runs;
// it carries no synchronisation, so do not mutate it while a call that is
// copying it is in flight.
type PPRPushOptions struct {
	// Damping is the random-jump probability (alpha; typical 0.85).
	Damping float64
	// Epsilon stops propagation when residue/outdeg falls below it.
	Epsilon float64
	// MaxSteps caps the number of push operations for safety.
	MaxSteps int
}

// DefaultPPRPushOptions returns the Andersen-Chung-Lang reference
// parameters (damping 0.85, epsilon 1e-6, max 1e7 steps).
func DefaultPPRPushOptions() PPRPushOptions {
	return PPRPushOptions{Damping: 0.85, Epsilon: 1e-6, MaxSteps: 10_000_000}
}

// PersonalisedPushPageRank computes the personalised PageRank
// vector seeded at src using the local-push algorithm
// (Andersen-Chung-Lang, FOCS 2006). Returns the rank vector indexed
// by NodeID.
//
// The algorithm pays only for the edges it touches, so on large
// graphs with a small high-probability cluster it runs in roughly
// O(1/epsilon) time rather than O(V+E).
//
// Dangling-node handling matches the ACL paper: residue at a node
// with out-degree 0 is teleported back to src (probability alpha)
// rather than redistributed to non-existent neighbours.
//
// The rank vector does not sum to 1: the push stops with residue left
// at every node it reached, and each push conserves mass, so
// Σ rank = 1 − Σ residue. When the run ends because no node is above
// the threshold (not because MaxSteps was reached), every residue r(v)
// is below Epsilon·max(outdeg(v), 1), so
// Σ residue < Epsilon · Σ_{v reached} max(outdeg(v), 1). A smaller
// Epsilon brings the sum closer to 1.
//
// Concurrency: safe to invoke from any number of goroutines on a
// shared CSR.
func PersonalisedPushPageRank[W any](c *csr.CSR[W], src graph.NodeID, opts PPRPushOptions) ([]float64, error) {
	defer metrics.Time("search.centrality.PersonalisedPushPageRank").Stop()
	res, err := PersonalisedPushPageRankCtx(context.Background(), c, src, opts)
	if err != nil {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRank.errors", 1)
	}
	return res, err
}

// PersonalisedPushPageRankCtx is the context-aware variant of
// [PersonalisedPushPageRank]. ctx.Err() is checked every 4096 worklist
// pops; on cancellation returns (nil, wrapped ctx.Err()).
//
// canonical ACL push: defaults + worklist loop + dangling teleport
func PersonalisedPushPageRankCtx[W any](ctx context.Context, c *csr.CSR[W], src graph.NodeID, opts PPRPushOptions) ([]float64, error) {
	defer metrics.Time("search.centrality.PersonalisedPushPageRankCtx").Stop()
	if hasInvalidFloat(opts.Damping, opts.Epsilon) {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankCtx.errors", 1)
		return nil, ErrInvalidInput
	}
	// Zero is the Go zero-value sentinel meaning "use the default".
	// Only explicitly out-of-range values are rejected.
	if opts.Damping != 0 && (opts.Damping <= 0 || opts.Damping >= 1) {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankCtx.errors", 1)
		return nil, ErrInvalidInput
	}
	if opts.Epsilon < 0 {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankCtx.errors", 1)
		return nil, ErrInvalidInput
	}
	if opts.Damping == 0 {
		opts.Damping = 0.85
	}
	if opts.Epsilon == 0 {
		opts.Epsilon = 1e-6
	}
	if opts.MaxSteps <= 0 {
		opts.MaxSteps = 10_000_000
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	n := len(verts) - 1
	if n <= 0 || uint64(src)+1 >= uint64(len(verts)) {
		return nil, nil
	}
	rank := make([]float64, n)
	res := make([]float64, n)
	res[uint64(src)] = 1
	queue := []int{int(src)}
	inQ := make([]bool, n)
	inQ[uint64(src)] = true

	enqueueIfHot := func(node int) {
		if inQ[node] {
			return
		}
		deg := verts[node+1] - verts[node]
		var hot bool
		if deg == 0 {
			// Dangling: any residue above epsilon is "hot" — its
			// mass will be teleported to src on the next pop.
			hot = res[node] >= opts.Epsilon
		} else {
			hot = res[node]/float64(deg) >= opts.Epsilon
		}
		if hot {
			queue = append(queue, node)
			inQ[node] = true
		}
	}

	steps := 0
	// qh is the read cursor into queue; the [0:qh) prefix has already
	// been consumed. The slice is append-only between compactions: a
	// node re-enters via enqueueIfHot whenever it re-activates, so the
	// consumed prefix is dead memory. compactWorklist reclaims it once
	// the prefix dominates, keeping cap(queue) tracking the live frontier
	// rather than growing toward MaxSteps total pushes (see the helper).
	qh := 0
	for qh < len(queue) && steps < opts.MaxSteps {
		if steps&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.centrality.PersonalisedPushPageRankCtx.errors", 1)
				return nil, err
			}
		}
		queue, qh = compactWorklist(queue, qh)
		if pprWorklistObserver != nil {
			pprWorklistObserver(len(queue), cap(queue))
		}
		v := queue[qh]
		qh++
		inQ[v] = false
		rv := res[v]
		deg := int(verts[v+1] - verts[v])
		if deg == 0 {
			// Dangling node: absorb (1-alpha)*rv into rank, teleport
			// alpha*rv back to src per ACL.
			rank[v] += (1 - opts.Damping) * rv
			res[v] = 0
			res[uint64(src)] += opts.Damping * rv
			enqueueIfHot(int(src))
			steps++
			continue
		}
		// Threshold check (no +1 hack: deg > 0 here).
		if rv/float64(deg) < opts.Epsilon {
			continue
		}
		rank[v] += (1 - opts.Damping) * rv
		share := opts.Damping * rv / float64(deg)
		res[v] = 0
		for k := verts[v]; k < verts[v+1]; k++ {
			w := int(edges[k])
			res[w] += share
			enqueueIfHot(w)
		}
		steps++
	}
	// Note: no final residue-drain pass. The canonical PPR invariant
	// is that rank[i] + alpha-weighted residue accumulates the true
	// stationary mass within Epsilon. Folding the residue with a
	// (1-alpha) factor (as an earlier implementation did) double-counted the absorption
	// and biased the rank vector. Leaving residue in place keeps
	// rank monotonically convergent.
	//
	// Signal budget exhaustion when the worklist is not fully drained.
	// The caller receives the partial rank accumulated so far together
	// with ErrMaxStepsExceeded so it can decide whether to use or
	// discard the approximate result.
	if steps >= opts.MaxSteps && qh < len(queue) {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankCtx.errors", 1)
		return rank, ErrMaxStepsExceeded
	}
	return rank, nil
}

// pprCompactFloor is the minimum worklist length below which
// compaction is skipped. Reclaiming a handful of consumed entries is
// not worth the copy; the win only matters once the consumed prefix is
// large. Kept small so dense graphs compact promptly.
const pprCompactFloor = 64

// compactWorklist reclaims the consumed prefix of a push worklist.
//
// The PPR push loop consumes queue front-to-back via the read cursor qh
// while enqueueIfHot appends re-activated nodes to the back. Left alone,
// the backing array grows toward the total push count (MaxSteps),
// retaining tens of megabytes of dead, already-consumed entries for the
// duration of a single call. compactWorklist drops that dead prefix once
// it dominates the slice, so cap(queue) tracks the live frontier
// (length - qh) instead.
//
// It compacts only when the consumed prefix is at least half the current
// length and the length clears pprCompactFloor; this bounds the amortised
// copy cost to O(1) per consumed element while keeping the retained
// capacity within a constant factor of the live frontier.
//
// The relative order of the unconsumed elements [qh:len) is preserved
// exactly (a left shift), so FIFO consumption order — and therefore the
// computed rank vector — is byte-for-byte identical to the non-compacting
// loop. The returned cursor is the position of the first unconsumed
// element in the rewritten slice.
//
// inQ membership is keyed by NodeID, not by queue position, so no index
// remapping is required after the shift.
func compactWorklist(queue []int, qh int) ([]int, int) {
	if qh <= len(queue)/2 || len(queue) < pprCompactFloor {
		return queue, qh
	}
	// Shift the unconsumed tail to the front of the same backing array
	// and truncate. cap is retained, but length now reflects only the
	// live frontier, so subsequent appends reuse the reclaimed space
	// instead of growing the array.
	n := copy(queue, queue[qh:])
	return queue[:n], 0
}

// pprWorklistObserver is a test-only seam: when non-nil it is invoked at
// the top of every worklist iteration with the current (len, cap) of the
// push worklist, after any compaction. Production code leaves it nil, so
// the hot loop pays only a single nil-pointer comparison per pop. Tests
// install it to assert that the worklist capacity tracks the live
// frontier rather than the total push count.
var pprWorklistObserver func(qlen, qcap int)

// pprNode is the push state of one node touched by
// [PersonalisedPushPageRankSource].
type pprNode struct {
	rank, res float64
	deg       uint64
	degKnown  bool
	inQ       bool
}

// pprChunk is the reservation granularity of [pprBudget].
const pprChunk = 64 << 10

// pprBudget charges the push state to a memtrack account before it grows, in
// [pprChunk] steps falling back to the exact deficit, and returns everything
// on release. It mirrors the state accounting of the search package's source
// entry points (D11a). Owned by one call.
type pprBudget struct {
	acct       *memtrack.Account
	held, used int64
}

func (b *pprBudget) charge(n int64) error {
	need := b.used + n - b.held
	if need > 0 {
		step := max(need, pprChunk)
		if err := b.acct.Reserve(step); err != nil {
			if step == need {
				return fmt.Errorf("centrality: push state: %w", err)
			}
			if err := b.acct.Reserve(need); err != nil {
				return fmt.Errorf("centrality: push state: %w", err)
			}
			step = need
		}
		b.held += step
	}
	b.used += n
	return nil
}

func (b *pprBudget) release() {
	if b.held > 0 {
		b.acct.Release(b.held)
	}
	b.held, b.used = 0, 0
}

// PersonalisedPushPageRankSource is [PersonalisedPushPageRankCtx] over a
// search.AdjacencySource: the Andersen-Chung-Lang local push seeded at src over
// s's out-arcs, with the same options, defaults, dangling-node teleport and
// MaxSteps contract. It returns the rank of every node that received rank, in
// a map sized by the push's reach rather than by the id space (an absent node
// has rank 0); nil when src is absent from s.
//
// Out-degrees are read from s once per node the push touches and cached. The
// per-node state, the worklist and the neighbour buffer are charged to budget
// before they grow; a refusal returns an error wrapping
// memtrack.ErrPoolExhausted. Everything charged is released on return; the
// returned map is charged before it is built and is then the caller's. A nil budget
// returns search.ErrNoBudget. ctx is checked every 4096 pops and bounds the
// reads.
//
// Concurrency: PersonalisedPushPageRankSource owns s for its duration.
func PersonalisedPushPageRankSource[W any](ctx context.Context, s search.AdjacencySource[W], src graph.NodeID,
	opts PPRPushOptions, budget *memtrack.Account) (map[graph.NodeID]float64, error) {
	defer metrics.Time("search.centrality.PersonalisedPushPageRankSource").Stop()
	if budget == nil {
		return nil, search.ErrNoBudget
	}
	if hasInvalidFloat(opts.Damping, opts.Epsilon) ||
		(opts.Damping != 0 && (opts.Damping <= 0 || opts.Damping >= 1)) || opts.Epsilon < 0 {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankSource.errors", 1)
		return nil, ErrInvalidInput
	}
	if opts.Damping == 0 {
		opts.Damping = 0.85
	}
	if opts.Epsilon == 0 {
		opts.Epsilon = 1e-6
	}
	if opts.MaxSteps <= 0 {
		opts.MaxSteps = 10_000_000
	}
	b := pprBudget{acct: budget}
	defer b.release()
	rank, err := pprSourceCore(ctx, s, src, opts, &b)
	if err != nil {
		metrics.IncCounter("search.centrality.PersonalisedPushPageRankSource.errors", 1)
	}
	return rank, err
}

// outArcs names the out-arcs of one node of s, for the loops of pprSourceCore,
// which range over each. A sequence that Out returns through the interface is an
// allocation for every node; one of the two sources of package search, called on
// its own type, is inlined and costs none.
type outArcs[W any] struct {
	s    search.AdjacencySource[W]
	ctx  context.Context //nolint:containedctx // the arguments of one Out call, used by the statement that builds it
	node graph.NodeID
}

// each yields the arcs, as ranging over s.Out does.
func (a outArcs[W]) each(yield func(search.Arc[W]) bool) {
	switch s := a.s.(type) {
	case *search.CSRSource[W]:
		s.Out(a.ctx, a.node)(yield)
	case *search.CursorSource[W]:
		s.Out(a.ctx, a.node)(yield)
	default:
		s.Out(a.ctx, a.node)(yield)
	}
}

// pprSourceCore is the body of [PersonalisedPushPageRankSource]. On
// [ErrMaxStepsExceeded] it returns the partial rank with the error, as the
// CSR variant does.
func pprSourceCore[W any](ctx context.Context, s search.AdjacencySource[W], src graph.NodeID,
	opts PPRPushOptions, b *pprBudget) (map[graph.NodeID]float64, error) {
	ok, err := s.Has(ctx, src)
	if err != nil || !ok {
		return nil, err
	}
	var pn pprNode
	unitM := 2 * int64(unsafe.Sizeof(graph.NodeID(0))+unsafe.Sizeof(pn)+1)
	unitN := 2 * int64(unsafe.Sizeof(graph.NodeID(0)))
	var peakQ, peakBuf int
	admit := func(n int, peak *int, unit int64) error {
		if n <= *peak {
			return nil
		}
		if err := b.charge(int64(n-*peak) * unit); err != nil {
			return err
		}
		*peak = n
		return nil
	}

	state := make(map[graph.NodeID]*pprNode)
	// node returns the state of id, creating (and charging) it on first touch.
	node := func(id graph.NodeID) (*pprNode, error) {
		if st, ok := state[id]; ok {
			return st, nil
		}
		if err := b.charge(unitM); err != nil {
			return nil, err
		}
		st := &pprNode{}
		state[id] = st
		return st, nil
	}
	// degree returns id's out-degree, counting its arcs on first use. It must
	// not run while another iteration of s is open.
	degree := func(st *pprNode, id graph.NodeID) (uint64, error) {
		if st.degKnown {
			return st.deg, nil
		}
		var n uint64
		for range (outArcs[W]{s: s, ctx: ctx, node: id}).each {
			n++
		}
		if err := s.Err(); err != nil {
			return 0, err
		}
		st.deg, st.degKnown = n, true
		return n, nil
	}
	var queue []graph.NodeID
	qh := 0
	enqueueIfHot := func(id graph.NodeID) error {
		st, err := node(id)
		if err != nil || st.inQ {
			return err
		}
		deg, err := degree(st, id)
		if err != nil {
			return err
		}
		hot := st.res >= opts.Epsilon
		if deg > 0 {
			hot = st.res/float64(deg) >= opts.Epsilon
		}
		if !hot {
			return nil
		}
		if err := admit(len(queue)+1, &peakQ, unitN); err != nil {
			return err
		}
		queue = append(queue, id)
		st.inQ = true
		return nil
	}

	srcSt, err := node(src)
	if err != nil {
		return nil, err
	}
	srcSt.res = 1
	if err := admit(1, &peakQ, unitN); err != nil {
		return nil, err
	}
	queue = append(queue, src)
	srcSt.inQ = true

	var buf []graph.NodeID
	steps := 0
	for qh < len(queue) && steps < opts.MaxSteps {
		if steps&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		// Reclaim the consumed prefix once it dominates (compactWorklist).
		if qh > len(queue)/2 && len(queue) >= pprCompactFloor {
			n := copy(queue, queue[qh:])
			queue, qh = queue[:n], 0
		}
		v := queue[qh]
		qh++
		st := state[v]
		st.inQ = false
		rv := st.res
		deg, err := degree(st, v)
		if err != nil {
			return nil, err
		}
		if deg == 0 {
			st.rank += (1 - opts.Damping) * rv
			st.res = 0
			srcSt.res += opts.Damping * rv
			if err := enqueueIfHot(src); err != nil {
				return nil, err
			}
			steps++
			continue
		}
		if rv/float64(deg) < opts.Epsilon {
			continue
		}
		st.rank += (1 - opts.Damping) * rv
		share := opts.Damping * rv / float64(deg)
		st.res = 0
		// Collect the arcs first: enqueueIfHot reads neighbour degrees
		// through s, which holds one iteration at a time.
		buf = buf[:0]
		var gerr error
		for a := range (outArcs[W]{s: s, ctx: ctx, node: v}).each {
			if gerr = admit(len(buf)+1, &peakBuf, unitN); gerr != nil {
				break
			}
			buf = append(buf, a.To)
		}
		if gerr == nil {
			gerr = s.Err()
		}
		if gerr != nil {
			return nil, gerr
		}
		for _, w := range buf {
			wst, err := node(w)
			if err != nil {
				return nil, err
			}
			wst.res += share
			if err := enqueueIfHot(w); err != nil {
				return nil, err
			}
		}
		steps++
	}
	if err := b.charge(int64(len(state)) * 2 * int64(unsafe.Sizeof(graph.NodeID(0))+unsafe.Sizeof(float64(0))+1)); err != nil {
		return nil, err
	}
	rank := make(map[graph.NodeID]float64, len(state))
	for id, st := range state {
		if st.rank != 0 {
			rank[id] = st.rank
		}
	}
	if steps >= opts.MaxSteps && qh < len(queue) {
		return rank, ErrMaxStepsExceeded
	}
	return rank, nil
}
