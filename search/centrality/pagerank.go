package centrality

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"runtime"
	"runtime/pprof"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// pageRankParallelThreshold is the live-node count below which the
// sequential push-based SpMV is used and the reverse-CSR transpose is
// skipped entirely. Below this size the one-time O(V+E) transpose build
// plus the goroutine fan-out/join overhead dominates the per-iteration
// SpMV, so the serial path is strictly faster. The threshold was chosen
// empirically (see BenchmarkPageRank_* in pagerank_parallel_test.go):
// the parallel pull path overtakes the serial push path on graphs of a
// few thousand live nodes and upward.
const pageRankParallelThreshold = 2048

// ErrInvalidInput is returned by centrality algorithms when their
// float options contain an invalid value: NaN, +/-Inf, or an
// out-of-range parameter (e.g. Damping outside (0,1), negative
// Tolerance/Epsilon). Non-finite or out-of-range inputs propagate
// through the power-iteration and push loops and silently corrupt
// the rank vector; validating once at entry is mandatory.
var ErrInvalidInput = errors.New("centrality: input option is invalid (NaN, Inf, or out of range)")

// ErrMaxStepsExceeded is returned by [PersonalisedPushPageRank] and
// [PersonalisedPushPageRankCtx] when the MaxSteps budget is reached
// before the residue converges to Epsilon. The returned rank vector
// is the partial result accumulated so far and does NOT satisfy the
// ε-approximation guarantee.
var ErrMaxStepsExceeded = errors.New("centrality: MaxSteps budget exhausted before convergence")

// ErrNonPositiveWeight is returned by [WeightedBetweenness] and
// [WeightedBetweennessCtx] when any edge weight is zero or negative.
// Brandes' weighted variant builds a predecessor DAG ordered by
// shortest-path distance using Dijkstra; zero-weight edges connect
// two nodes at equal distance, which can cause a node to be settled
// (and its σ consumed downstream) before a later-settled equal-distance
// predecessor has accumulated its contribution — making σ inconsistent
// and silently corrupting the centrality values. Strictly positive
// weights are therefore required.
var ErrNonPositiveWeight = errors.New("centrality: edge weight must be strictly positive")

// hasInvalidFloat returns true when any of values is NaN or +/-Inf.
func hasInvalidFloat(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return true
		}
	}
	return false
}

// PageRankOptions configures [PageRank].
//
// It is taken by value, so [PageRankCtx] applies its defaults to its own copy
// and never writes the caller's. Concurrency: one PageRankOptions may configure
// any number of concurrent runs; it carries no synchronisation, so do not
// mutate it while a call that is copying it is in flight. The [PageRankBudget]
// it may point to is itself safe for concurrent use.
type PageRankOptions struct {
	Damping       float64
	MaxIterations int
	Tolerance     float64

	// Budget, when non-nil, bounds the parallel pull-path workers this run
	// may start, shared with every other run that passes the same budget.
	// A run takes up to GOMAXPROCS workers from it without blocking and
	// returns them on every exit path. When fewer than two are free, the
	// run uses one worker on the calling goroutine instead: the inline pull
	// SpMV when c is symmetric by construction ([csr.CSR.KnownSymmetric]),
	// otherwise the serial push SpMV. Both produce the scores the serial
	// path produces, bit for bit. With a budget the worker count of a run
	// depends on concurrent load, so the across-worker-count note in
	// [PageRank]'s Determinism applies between runs (rmp #2605). A nil
	// Budget keeps the unbudgeted behaviour: every run above the parallel
	// threshold starts GOMAXPROCS workers.
	Budget *PageRankBudget
}

// PageRankBudget is a fixed pool of PageRank worker slots shared by
// concurrent [PageRank], [PageRankCtx] and [PageRanker.Run] calls through
// [PageRankOptions.Budget]. It bounds the total number of parallel pull-path
// worker goroutines those calls run at once, so concurrent callers stop
// multiplying GOMAXPROCS-sized pools (nested oversubscription) while a lone
// caller still gets the full parallel speed-up. Acquisition never blocks: a
// run that finds fewer than two free slots runs single-threaded instead.
//
// Concurrency: a PageRankBudget is safe for concurrent use by any number of
// goroutines and PageRank calls; its state is a single atomic counter. The
// caller owns it: create one per engine or workload with [NewPageRankBudget]
// and share it among the calls it should bound. It holds no goroutines and
// needs no Close.
type PageRankBudget struct {
	capacity int64
	inUse    atomic.Int64
}

// NewPageRankBudget returns a budget of capacity worker slots. A capacity
// of runtime.GOMAXPROCS(0) bounds concurrent PageRank calls to the cores
// available. It returns [ErrInvalidInput] when capacity < 1.
func NewPageRankBudget(capacity int) (*PageRankBudget, error) {
	if capacity < 1 {
		return nil, ErrInvalidInput
	}
	return &PageRankBudget{capacity: int64(capacity)}, nil
}

// Capacity reports the number of worker slots the budget holds.
func (b *PageRankBudget) Capacity() int { return int(b.capacity) }

// InUse reports the number of worker slots currently held by running
// PageRank calls. It is a point-in-time observation for utilisation metrics.
func (b *PageRankBudget) InUse() int { return int(b.inUse.Load()) }

// acquire takes up to want free slots without blocking and returns the
// number taken (0 when none is free).
func (b *PageRankBudget) acquire(want int) int {
	for {
		used := b.inUse.Load()
		free := b.capacity - used
		if free <= 0 {
			return 0
		}
		take := min(int64(want), free)
		if b.inUse.CompareAndSwap(used, used+take) {
			b.publish(used + take)
			return int(take)
		}
	}
}

// release returns n slots taken by acquire.
func (b *PageRankBudget) release(n int) {
	if n > 0 {
		b.publish(b.inUse.Add(-int64(n)))
	}
}

// Utilisation gauges of a PageRankBudget (rmp #2201), in worker slots:
// in_use after the acquire or release that published it, and capacity.
// Process-wide: with several budgets the most recent writer's values are shown.
const (
	metricPageRankBudgetInUse    = "search.centrality.pagerank_budget.in_use"
	metricPageRankBudgetCapacity = "search.centrality.pagerank_budget.capacity"
)

// publish records the budget's utilisation from the level an operation produced.
func (b *PageRankBudget) publish(inUse int64) {
	metrics.SetGauge(metricPageRankBudgetInUse, float64(inUse))
	metrics.SetGauge(metricPageRankBudgetCapacity, float64(b.capacity))
}

// pageRankPullWorkers selects the SpMV regime of one run. It returns
// workers == 0 for the serial push path and workers >= 1 for the pull path
// (workers == 1 runs inline on the caller, with no goroutine), plus held, the
// budget slots the caller must release when the run ends. Without a budget
// the regime is the unbudgeted one: GOMAXPROCS workers (clamped to n) when
// GOMAXPROCS > 1 and live reaches pageRankParallelThreshold, else serial.
func pageRankPullWorkers(b *PageRankBudget, live, n int, symmetric bool) (workers, held int) {
	workers = runtime.GOMAXPROCS(0)
	if workers <= 1 || live < pageRankParallelThreshold {
		return 0, 0
	}
	if workers > n {
		workers = n
	}
	if b == nil {
		return workers, 0
	}
	held = b.acquire(workers)
	if held >= 2 {
		return held, held
	}
	b.release(held)
	metrics.IncCounter("search.centrality.PageRank.budget.exhausted", 1)
	if symmetric {
		// A symmetric CSR is its own transpose, so the pull path costs no
		// reverse build; one inline worker is faster than the push form.
		return 1, 0
	}
	return 0, 0
}

// DefaultPageRankOptions returns the classic Brin-Page parameters
// (damping 0.85, max 100 iterations, tolerance 1e-6).
func DefaultPageRankOptions() PageRankOptions {
	return PageRankOptions{Damping: 0.85, MaxIterations: 100, Tolerance: 1e-6}
}

// PageRank runs the in-memory power-iteration form of PageRank
// over c and returns the per-NodeID rank slice plus the iteration
// count to convergence (capped at MaxIterations).
//
// The returned slice has length c.MaxNodeID(); only NodeIDs that
// participate in at least one edge (live nodes) carry non-zero rank.
// The sum over the slice equals 1.0 within numerical tolerance.
//
// Concurrency: PageRank is safe to invoke from any number of
// goroutines on a snapshot CSR. It allocates the returned rank vector per
// call and borrows its scratch rank vector from an internal pool that is
// safe for concurrent use; the returned slice is caller-owned and is never
// reused or mutated by a later call.
//
// Algorithm. The implementation is the textbook power-iteration form
// with proper handling of dangling nodes (nodes with out-degree 0):
// at each iteration the mass currently held by dangling nodes is
// redistributed uniformly across all live nodes, modelling them as
// teleporting their entire share back into the system. This ensures
// total mass is conserved and the result is a true stationary
// distribution.
//
// Parallelism. On graphs with at least pageRankParallelThreshold live
// nodes and when GOMAXPROCS > 1, the per-iteration sparse mat-vec runs
// the pull formulation (next[v] = baseShare + d·Σ_{u∈in(v)} cur[u]/
// outdeg[u]) over a reverse-CSR, partitioned across a persistent worker
// pool by approximately equal in-edge count. Each next[v] is computed
// independently with no write contention, and every vertex sums its
// in-edges in the fixed reverse-CSR order, so each ITERATE is bit-for-bit
// identical to the serial path regardless of GOMAXPROCS or worker
// scheduling. The returned scores are too in every measurement taken —
// 17 280 serial-versus-parallel comparisons found zero divergences — but
// that is an empirical result rather than a guarantee, because the
// convergence test reads an L1 delta whose reduction is not associative
// across worker counts. See Determinism below for the measured spread
// and its bound (rmp #2605). Smaller graphs use the serial push form
// unchanged and pay neither the reverse-CSR transpose nor any goroutine
// overhead.
func PageRank[W any](c *csr.CSR[W], opts PageRankOptions) (ranks []float64, iterations int, err error) {
	defer metrics.Time("search.centrality.PageRank").Stop()
	ranks, iterations, err = PageRankCtx(context.Background(), c, opts)
	if err != nil {
		metrics.IncCounter("search.centrality.PageRank.errors", 1)
	}
	return ranks, iterations, err
}

// PageRankCtx is the context-aware variant of [PageRank]. ctx.Err()
// is checked at every iteration boundary; on cancellation returns
// (nil, 0, wrapped ctx.Err()).
//
// This is the one-shot hot path: its computation is kept as a single
// monolithic function (rather than routed through the [PageRanker] state
// machinery) so the compiler keeps every working buffer in one frame —
// extracting it behind a method boundary measurably regressed the
// parallel SpMV by ~3%. [PageRanker.Run] carries the reusable variant for
// repeated queries.
//
// canonical power-iteration: defaults + live detection + iteration loop
func PageRankCtx[W any](ctx context.Context, c *csr.CSR[W], opts PageRankOptions) (ranks []float64, iterations int, err error) {
	defer metrics.Time("search.centrality.PageRankCtx").Stop()
	opts, err = validatePageRankOptions(opts)
	if err != nil {
		metrics.IncCounter("search.centrality.PageRankCtx.errors", 1)
		return nil, 0, err
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	n := len(verts) - 1
	if n <= 0 {
		return nil, 0, nil
	}

	// A node is "live" if it has at least one incident edge (in or out).
	// Dangling sinks (out-degree 0, in-degree > 0) count as live;
	// totally isolated ghost slots from sharded NodeID packing do not.
	isLive := make([]bool, n)
	// outdeg is logically an unsigned integer count; storing it as
	// uint32 halves its memory footprint (n nodes saved 4 bytes each
	// vs the v1.0 float64) and doubles its L1 lane density. The
	// per-source float64 conversion at use site is a single FCVT
	// instruction with no measurable cost on M4-class cores.
	outdeg := make([]uint32, n)
	for i := 0; i < n; i++ {
		deg := verts[i+1] - verts[i]
		if deg > 0 {
			outdeg[i] = uint32(deg)
			isLive[i] = true
			for k := verts[i]; k < verts[i+1]; k++ {
				isLive[int(edges[k])] = true
			}
		}
	}
	live := 0
	for i := 0; i < n; i++ {
		if isLive[i] {
			live++
		}
	}
	if live == 0 {
		return make([]float64, n), 0, nil
	}

	// cur starts as result, the caller-owned buffer: freshly allocated and
	// therefore zero in every non-live slot. next is pooled scratch (rmp
	// #3111) whose stale contents are never read, because both the serial
	// seed loop and the parallel runRange overwrite every next[i] before any
	// read. The per-iteration swap moves the final vector into either
	// buffer; finishPageRankScratch always hands back result and returns the
	// scratch to its pool, so a returned slice never aliases a pooled one.
	result := make([]float64, n)
	scratch := acquirePageRankScratch(n)
	cur := result
	next := *scratch
	initRank := 1.0 / float64(live)
	for i := 0; i < n; i++ {
		if isLive[i] {
			cur[i] = initRank
		}
	}
	teleport := (1 - opts.Damping) / float64(live)

	// Decide once whether to run the parallel pull-formulation SpMV. The
	// pull path requires the reverse-CSR (in-edges); it is built once and
	// reused across every iteration. For graphs below the threshold (or
	// when GOMAXPROCS == 1) the serial push path is used unchanged, so
	// tiny graphs never pay the transpose nor the goroutine overhead.
	workers, held := pageRankPullWorkers(opts.Budget, live, n, c.KnownSymmetric())
	defer opts.Budget.release(held)
	useParallel := workers > 0
	var engine *pageRankEngine
	if useParallel {
		// Build only the reverse-CSR structure (offsets + in-neighbour
		// ids). The full csr.BuildReverse also transposes the weight and
		// handle columns, which PageRank never reads — for an int64- or
		// otherwise-weighted CSR that is a large wasted allocation and an
		// extra serial pass that dominates the per-iteration win when the
		// iteration count is small. The lean structure-only transpose
		// keeps the one-time O(V+E) cost minimal.
		revVerts, revEdges := pageRankReverseStructure(c, verts, edges, n)
		// The two per-source contribution vectors of the pull SpMV (rmp
		// #2880) are pure scratch: borrowed from the pool and returned when
		// the run ends, on every exit path.
		contribA := acquirePageRankScratch(n)
		contribB := acquirePageRankScratch(n)
		defer releasePageRankScratch(contribA)
		defer releasePageRankScratch(contribB)
		engine = newPageRankEngine(ctx, workers, revVerts, revEdges, n, *contribA, *contribB)
		engine.seedContrib(cur, outdeg, opts.Damping)
		defer engine.close()
	}

	for iter := 1; iter <= opts.MaxIterations; iter++ {
		if cerr := ctx.Err(); cerr != nil {
			metrics.IncCounter("search.centrality.PageRankCtx.errors", 1)
			releasePageRankScratch(scratch)
			return nil, 0, cerr
		}
		// Dangling mass: sum of cur[i] for live nodes with no out-edges.
		// Redistributed uniformly across all live nodes (canonical PageRank).
		// This O(V) reduction stays sequential (cheap, and its fixed
		// increasing-i order keeps the float sum deterministic).
		var danglingMass float64
		for i := 0; i < n; i++ {
			if isLive[i] && outdeg[i] == 0 {
				danglingMass += cur[i]
			}
		}
		baseShare := teleport + opts.Damping*danglingMass/float64(live)

		var delta float64
		if useParallel {
			// Cancellation is honoured at iteration granularity: a worker
			// runs its whole O(E/workers) range without polling ctx, then
			// ctx.Err() is checked here and at the top of the loop. One
			// iteration's SpMV is sub-millisecond per worker at the
			// parallel threshold, so cancellation latency stays bounded by
			// a single step plus the barrier.
			delta = engine.iterate(next, cur, isLive, outdeg, baseShare, opts.Damping)
			if cerr := ctx.Err(); cerr != nil {
				metrics.IncCounter("search.centrality.PageRankCtx.errors", 1)
				releasePageRankScratch(scratch)
				return nil, 0, cerr
			}
		} else {
			// Seed every live node with teleport + dangling redistribution.
			for i := 0; i < n; i++ {
				if isLive[i] {
					next[i] = baseShare
				} else {
					next[i] = 0
				}
			}

			// Distribute outgoing mass from non-dangling sources (push SpMV).
			for src := 0; src < n; src++ {
				if outdeg[src] == 0 {
					continue
				}
				share := opts.Damping * cur[src] / float64(outdeg[src])
				for k := verts[src]; k < verts[src+1]; k++ {
					next[int(edges[k])] += share
				}
			}

			// L1 delta.
			for i := 0; i < n; i++ {
				d := next[i] - cur[i]
				if d < 0 {
					d = -d
				}
				delta += d
			}
		}

		cur, next = next, cur
		if delta < opts.Tolerance {
			return finishPageRankScratch(result, cur, scratch), iter, nil
		}
	}
	return finishPageRankScratch(result, cur, scratch), opts.MaxIterations, nil
}

// pageRankScratchPools recycles the one-shot PageRank scratch rank vector
// across calls (rmp #3111). A one-shot run needs two n-length vectors: one is
// returned to the caller and must be fresh, the other is pure scratch and is
// borrowed from here. The pools are indexed by capacity class bits.Len(cap):
// class k holds buffers whose capacity lies in [2^(k-1), 2^k), so a request
// for n reuses any pooled buffer of its class that is large enough. The array
// is fixed-size, so the number of pools is bounded, and every sync.Pool is
// drained by the garbage collector, so idle scratch is reclaimed rather than
// retained. Concurrency: sync.Pool is safe for concurrent use, and a buffer
// is owned by exactly one run between acquire and release.
var pageRankScratchPools [bits.UintSize + 1]sync.Pool

// acquirePageRankScratch borrows a scratch vector of length n. Its contents
// are unspecified: the caller must write every element before reading it.
func acquirePageRankScratch(n int) *[]float64 {
	metrics.IncCounter("search.pool.pagerank_scratch.get", 1)
	if p, ok := pageRankScratchPools[bits.Len(uint(n))].Get().(*[]float64); ok && cap(*p) >= n {
		*p = (*p)[:n]
		return p
	}
	metrics.IncCounter("search.pool.pagerank_scratch.new", 1)
	// Pool miss, or a pooled buffer of this class too small for n: the
	// smaller buffer is left to the collector rather than re-pooled.
	buf := make([]float64, n)
	return &buf
}

// releasePageRankScratch returns a scratch vector to its capacity class.
func releasePageRankScratch(p *[]float64) {
	metrics.IncCounter("search.pool.pagerank_scratch.put", 1)
	pageRankScratchPools[bits.Len(uint(cap(*p)))].Put(p)
}

// finishPageRankScratch ends a one-shot run whose final rank vector is cur,
// which is either result (the fresh caller-owned buffer) or the pooled
// scratch. It always returns result: when the iteration count left the final
// vector in the scratch buffer, it is first copied into result bit for bit,
// so the slice handed to the caller never aliases a pooled buffer. The
// scratch is then released.
func finishPageRankScratch(result, cur []float64, scratch *[]float64) []float64 {
	if &cur[0] != &result[0] {
		copy(result, cur)
	}
	releasePageRankScratch(scratch)
	return result
}

// validatePageRankOptions rejects invalid float options and fills in the
// zero-value defaults, returning the canonicalised options. It is the
// single validation site shared by [PageRankCtx] and [PageRanker.Run].
func validatePageRankOptions(opts PageRankOptions) (PageRankOptions, error) {
	if hasInvalidFloat(opts.Damping, opts.Tolerance) {
		return opts, ErrInvalidInput
	}
	// Zero is the Go zero-value sentinel meaning "use the default".
	// Only explicitly out-of-range values are rejected.
	if opts.Damping != 0 && (opts.Damping <= 0 || opts.Damping >= 1) {
		return opts, ErrInvalidInput
	}
	if opts.Tolerance < 0 {
		return opts, ErrInvalidInput
	}
	if opts.Damping == 0 {
		opts.Damping = 0.85
	}
	if opts.MaxIterations <= 0 {
		opts.MaxIterations = 100
	}
	if opts.Tolerance <= 0 {
		opts.Tolerance = 1e-6
	}
	return opts, nil
}

// pageRankState bundles the CSR-derived working storage for one PageRank
// computation: the live/out-degree topology (a pure function of the CSR)
// and the two rank vectors. A fresh state is built per one-shot call; a
// [PageRanker] reuses one state across repeated runs to amortise the
// allocations and the reverse-CSR transpose.
type pageRankState[W any] struct {
	isLive   []bool
	outdeg   []uint32
	cur      []float64
	next     []float64
	revVerts []uint64 // reverse-CSR offsets (lazy, cached on a PageRanker)
	revEdges []graph.NodeID
	// contribA/contribB are the pull SpMV's per-source contribution
	// vectors (rmp #2880), allocated with the reverse structure on the
	// first parallel run and cached with it.
	contribA []float64
	contribB []float64
	n        int
	live     int
	revInit  bool // whether revVerts/revEdges/contribA/contribB have been built
}

// newPageRankState builds the CSR-derived topology (isLive, outdeg, live
// count) and allocates the two rank vectors. Returns nil when the graph
// is empty (n <= 0). The reverse-CSR structure is NOT built here; it is
// materialised lazily by run when the parallel path is selected.
func newPageRankState[W any](c *csr.CSR[W]) *pageRankState[W] {
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	n := len(verts) - 1
	if n <= 0 {
		return nil
	}
	// A node is "live" if it has at least one incident edge (in or out).
	// Dangling sinks (out-degree 0, in-degree > 0) count as live;
	// totally isolated ghost slots from sharded NodeID packing do not.
	isLive := make([]bool, n)
	// outdeg is logically an unsigned integer count; storing it as
	// uint32 halves its memory footprint (n nodes saved 4 bytes each
	// vs the v1.0 float64) and doubles its L1 lane density. The
	// per-source float64 conversion at use site is a single FCVT
	// instruction with no measurable cost on M4-class cores.
	outdeg := make([]uint32, n)
	for i := 0; i < n; i++ {
		deg := verts[i+1] - verts[i]
		if deg > 0 {
			outdeg[i] = uint32(deg)
			isLive[i] = true
			for k := verts[i]; k < verts[i+1]; k++ {
				isLive[int(edges[k])] = true
			}
		}
	}
	live := 0
	for i := 0; i < n; i++ {
		if isLive[i] {
			live++
		}
	}
	return &pageRankState[W]{
		n:      n,
		live:   live,
		isLive: isLive,
		outdeg: outdeg,
		cur:    make([]float64, n),
		next:   make([]float64, n),
	}
}

// run executes the power iteration over the prepared state. With a nil
// prior the cur vector is re-seeded uniformly each call, so a reused state
// yields a result identical to a one-shot call; a non-nil prior seeds it
// from that vector instead (see [PageRanker.RunFrom]). opts must already
// be validated/defaulted.
//
// canonical power-iteration: live re-seed + parallel/serial dispatch + iteration loop
func (st *pageRankState[W]) run(ctx context.Context, c *csr.CSR[W], opts PageRankOptions, prior []float64) (ranks []float64, iterations int, err error) {
	// Hoist every field the hot loop touches into locals so the loop body
	// reads stack/registers rather than chasing the *pageRankState pointer
	// each iteration — matching the locals-only form of the original
	// monolithic implementation.
	n := st.n
	live := st.live
	isLive := st.isLive
	outdeg := st.outdeg
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()

	// Re-seed cur from scratch (a reused state may hold a previous run's
	// values; the one-shot path's cur is already fresh zeros). next is not
	// re-seeded here: both the serial seed loop and the parallel runRange
	// fully overwrite every next[i] at the start of each iteration before
	// any read, so a stale next from a previous run is never observed.
	cur := st.cur
	next := st.next
	warm, err := st.seedFrom(prior)
	if err != nil {
		return nil, 0, err
	}
	if !warm {
		initRank := 1.0 / float64(live)
		for i := 0; i < n; i++ {
			if isLive[i] {
				cur[i] = initRank
			} else {
				cur[i] = 0
			}
		}
	}
	teleport := (1 - opts.Damping) / float64(live)

	// Decide once whether to run the parallel pull-formulation SpMV. The
	// pull path requires the reverse-CSR (in-edges); it is built once and
	// reused across every iteration (and, on a PageRanker, across every
	// query). For graphs below the threshold (or when GOMAXPROCS == 1) the
	// serial push path is used unchanged, so tiny graphs never pay the
	// transpose nor the goroutine overhead.
	workers, held := pageRankPullWorkers(opts.Budget, live, n, c.KnownSymmetric())
	defer opts.Budget.release(held)
	useParallel := workers > 0
	var engine *pageRankEngine
	if useParallel {
		// Build only the reverse-CSR structure (offsets + in-neighbour
		// ids), and cache it on the state. The full csr.BuildReverse also
		// transposes the weight and handle columns, which PageRank never
		// reads — for an int64- or otherwise-weighted CSR that is a large
		// wasted allocation and an extra serial pass that dominates the
		// per-iteration win when the iteration count is small. The lean
		// structure-only transpose keeps the one-time O(V+E) cost minimal,
		// and a reused state pays it only on the first parallel run.
		if !st.revInit {
			st.revVerts, st.revEdges = pageRankReverseStructure(c, verts, edges, n)
			st.contribA = make([]float64, n)
			st.contribB = make([]float64, n)
			st.revInit = true
		}
		engine = newPageRankEngine(ctx, workers, st.revVerts, st.revEdges, n, st.contribA, st.contribB)
		engine.seedContrib(cur, outdeg, opts.Damping)
		defer engine.close()
	}

	for iter := 1; iter <= opts.MaxIterations; iter++ {
		if cerr := ctx.Err(); cerr != nil {
			metrics.IncCounter("search.centrality.PageRankCtx.errors", 1)
			return nil, 0, cerr
		}
		// Dangling mass: sum of cur[i] for live nodes with no out-edges.
		// Redistributed uniformly across all live nodes (canonical PageRank).
		// This O(V) reduction stays sequential (cheap, and its fixed
		// increasing-i order keeps the float sum deterministic).
		var danglingMass float64
		for i := 0; i < n; i++ {
			if isLive[i] && outdeg[i] == 0 {
				danglingMass += cur[i]
			}
		}
		baseShare := teleport + opts.Damping*danglingMass/float64(live)

		var delta float64
		if useParallel {
			// Cancellation is honoured at iteration granularity: a worker
			// runs its whole O(E/workers) range without polling ctx, then
			// ctx.Err() is checked here and at the top of the loop. One
			// iteration's SpMV is sub-millisecond per worker at the
			// parallel threshold, so cancellation latency stays bounded by
			// a single step plus the barrier.
			delta = engine.iterate(next, cur, isLive, outdeg, baseShare, opts.Damping)
			if cerr := ctx.Err(); cerr != nil {
				metrics.IncCounter("search.centrality.PageRankCtx.errors", 1)
				return nil, 0, cerr
			}
		} else {
			// Seed every live node with teleport + dangling redistribution.
			for i := 0; i < n; i++ {
				if isLive[i] {
					next[i] = baseShare
				} else {
					next[i] = 0
				}
			}

			// Distribute outgoing mass from non-dangling sources (push SpMV).
			for src := 0; src < n; src++ {
				if outdeg[src] == 0 {
					continue
				}
				share := opts.Damping * cur[src] / float64(outdeg[src])
				for k := verts[src]; k < verts[src+1]; k++ {
					next[int(edges[k])] += share
				}
			}

			// L1 delta.
			for i := 0; i < n; i++ {
				d := next[i] - cur[i]
				if d < 0 {
					d = -d
				}
				delta += d
			}
		}

		cur, next = next, cur
		if delta < opts.Tolerance {
			st.cur, st.next = cur, next
			return cur, iter, nil
		}
	}
	st.cur, st.next = cur, next
	return cur, opts.MaxIterations, nil
}

// seedFrom seeds st.cur from prior for a warm start (rmp #2198) and reports
// whether it did. It returns false, leaving st.cur untouched, when prior is
// nil or carries no mass on any live node; the caller then seeds the cold
// uniform vector. prior is validated in full before st.cur is written, so
// prior may alias st.cur (the slice a previous Run returned) and a rejected
// prior leaves the state unchanged.
//
// prior[i] seeds live node i; entries of non-live nodes and indices at or
// beyond len(prior) seed 0. The live entries are normalised to sum 1, so a
// prior from a graph with a different live set is still a probability
// vector over this one.
func (st *pageRankState[W]) seedFrom(prior []float64) (bool, error) {
	if prior == nil {
		return false, nil
	}
	isLive, cur := st.isLive, st.cur
	m := min(len(prior), st.n)
	var sum float64
	for i, v := range prior {
		if v < 0 || hasInvalidFloat(v) {
			return false, ErrInvalidInput
		}
		if i < m && isLive[i] {
			sum += v
		}
	}
	if hasInvalidFloat(sum) {
		return false, ErrInvalidInput
	}
	if sum == 0 {
		return false, nil
	}
	for i := 0; i < st.n; i++ {
		if i < m && isLive[i] {
			cur[i] = prior[i] / sum
		} else {
			cur[i] = 0
		}
	}
	return true, nil
}

// PageRanker is a stateful, reusable PageRank computer bound to one
// immutable CSR snapshot. It caches the CSR-derived working storage —
// the live/out-degree topology and, on the parallel path, the reverse-CSR
// transpose — so that repeated [PageRanker.Run] calls on the same
// snapshot skip those one-time allocations. It mirrors the stateless
// [PageRank] / stateful split used elsewhere in the package (e.g.
// search.Dijkstra vs search.DijkstraInto).
//
// Use it for repeated-query workloads (parameter sweeps over Damping or
// MaxIterations, convergence studies, A/B comparisons) on a single graph.
// For a single computation, prefer the one-shot [PageRank]. After the
// graph changes, [PageRanker.RunFrom] on a PageRanker over the new
// snapshot warm-starts from the previous result and converges in fewer
// iterations.
//
// The cached state is the live/out-degree topology (5 bytes per NodeID
// slot), two rank vectors (16 bytes per slot) and, once a run has taken
// the parallel path, the reverse-CSR structure plus two contribution
// vectors (16 bytes per slot).
//
// # Concurrency
//
// A PageRanker owns mutable working buffers and is therefore NOT safe for
// concurrent use: a single PageRanker must not have Run invoked from more
// than one goroutine at a time. To run PageRank concurrently over a shared
// CSR, give each goroutine its own PageRanker (or call the one-shot
// [PageRank]); because the underlying CSR is immutable and read-only,
// independent PageRankers over the same snapshot are race-free.
//
// # Result aliasing
//
// The []float64 returned by Run aliases an internal buffer and is
// invalidated by the next Run call on the same PageRanker. Callers that
// need the rank vector to outlive the next Run must copy it.
type PageRanker[W any] struct {
	c     *csr.CSR[W]
	state *pageRankState[W]
}

// NewPageRanker builds a reusable PageRanker over the immutable snapshot
// c. The CSR-derived topology is built eagerly; the reverse-CSR transpose
// (needed only by the parallel path) is built lazily on the first Run
// that selects it and then cached for subsequent runs.
func NewPageRanker[W any](c *csr.CSR[W]) *PageRanker[W] {
	return &PageRanker[W]{c: c, state: newPageRankState[W](c)}
}

// Run computes PageRank over the bound snapshot with opts and returns the
// per-NodeID rank slice plus the iteration count to convergence. The
// returned slice aliases an internal buffer (see the type's Result
// aliasing note) and is invalidated by the next Run.
//
// The result is bit-for-bit identical to the equivalent one-shot
// [PageRankCtx] call: Run re-seeds the rank vectors from scratch on every
// invocation and consumes the same shared core, so reusing cached state
// changes only the allocation profile, never the output.
func (p *PageRanker[W]) Run(ctx context.Context, opts PageRankOptions) (ranks []float64, iterations int, err error) {
	defer metrics.Time("search.centrality.PageRanker.Run").Stop()
	opts, err = validatePageRankOptions(opts)
	if err != nil {
		metrics.IncCounter("search.centrality.PageRanker.Run.errors", 1)
		return nil, 0, err
	}
	if p.state == nil {
		// n <= 0: empty graph.
		return nil, 0, nil
	}
	if p.state.live == 0 {
		return make([]float64, p.state.n), 0, nil
	}
	return p.state.run(ctx, p.c, opts, nil)
}

// RunFrom is [PageRanker.Run] warm-started from prior, a previous rank
// vector — typically the result of a run over an earlier snapshot of the
// same graph (rmp #2198). It converges to the same stationary distribution
// as a cold Run, within the same tolerance: the power iteration contracts
// the L1 distance to the fixed point by the damping factor at every step
// from any non-negative start, so the start changes only how many
// iterations the run takes, never what it converges to. When prior is close
// to the answer — the graph changed little — that is far fewer iterations.
// The result is exact to opts.Tolerance, not an approximation, but it is not
// bit-identical to a cold Run: the iterates differ, so the last digits of
// the converged vector may differ.
//
// prior is indexed by NodeID. Entries of nodes that are not live in the
// bound snapshot, and NodeIDs at or beyond len(prior) (nodes added since),
// seed 0; the live entries are normalised to sum 1. A prior with no mass on
// any live node (including an empty one) falls back to the cold uniform
// seed, so the result is then bit-identical to Run. A nil prior is exactly
// Run. A negative, NaN or infinite entry returns [ErrInvalidInput] without
// changing any state.
//
// prior is only read; it may alias the slice a previous Run or RunFrom on
// this PageRanker returned, which RunFrom then overwrites as that slice's
// documented invalidation. The returned slice follows the type's Result
// aliasing note. Concurrency: as for Run, one goroutine at a time.
func (p *PageRanker[W]) RunFrom(ctx context.Context, opts PageRankOptions, prior []float64) (ranks []float64, iterations int, err error) {
	defer metrics.Time("search.centrality.PageRanker.RunFrom").Stop()
	opts, err = validatePageRankOptions(opts)
	if err != nil {
		metrics.IncCounter("search.centrality.PageRanker.RunFrom.errors", 1)
		return nil, 0, err
	}
	if p.state == nil {
		return nil, 0, nil
	}
	if p.state.live == 0 {
		return make([]float64, p.state.n), 0, nil
	}
	ranks, iterations, err = p.state.run(ctx, p.c, opts, prior)
	if err != nil {
		metrics.IncCounter("search.centrality.PageRanker.RunFrom.errors", 1)
	}
	return ranks, iterations, err
}

// pageRankReverseStructure returns the structure-only reverse-CSR of c
// (see [pageRankBuildReverseStructure]). A CSR that is symmetric by
// construction ([csr.CSR.KnownSymmetric]) is its own transpose — its run for
// v lists v's in-neighbours in increasing source-id order, exactly as the
// transpose would — so its own offsets and edges are returned without a copy.
// Both are immutable and only read by the pull SpMV.
func pageRankReverseStructure[W any](c *csr.CSR[W], verts []uint64, edges []graph.NodeID, n int) (revVerts []uint64, revEdges []graph.NodeID) {
	if c.KnownSymmetric() {
		return verts, edges
	}
	return pageRankBuildReverseStructure(verts, edges, n)
}

// pageRankBuildReverseStructure transposes the forward CSR (verts,
// edges) into a structure-only reverse-CSR: revVerts are the in-edge
// prefix-sum offsets (length n+1) and revEdges lists, for every vertex
// v, its in-neighbours u. Weights and edge handles are deliberately not
// transposed — PageRank reads neither, and on a weighted CSR copying
// them would add a large allocation and a serial pass.
//
// Order. In-neighbours are scattered in increasing source-id order (the
// outer loop visits u = 0..n-1 ascending), so revEdges[revVerts[v]:
// revVerts[v+1]] lists v's in-neighbours in the same order the serial
// push path accumulates contributions into next[v]. This is the
// property the bit-identity determinism argument relies on.
//
// Complexity: O(V + E) time, O(V + E) space (two integer arrays only).
func pageRankBuildReverseStructure(verts []uint64, edges []graph.NodeID, n int) (revVerts []uint64, revEdges []graph.NodeID) {
	revVerts = make([]uint64, n+1)
	// Pass 1: count in-degree per destination into revVerts[v+1].
	for u := 0; u < n; u++ {
		for k := verts[u]; k < verts[u+1]; k++ {
			revVerts[int(edges[k])+1]++
		}
	}
	// Prefix sum -> offsets.
	for i := 1; i <= n; i++ {
		revVerts[i] += revVerts[i-1]
	}
	revEdges = make([]graph.NodeID, revVerts[n])
	// Pass 2: scatter sources into reversed slots, advancing a per-dest
	// cursor. The cursor array reuses no extra type; it is a temporary.
	cursor := make([]uint64, n)
	for u := 0; u < n; u++ {
		for k := verts[u]; k < verts[u+1]; k++ {
			v := int(edges[k])
			revEdges[revVerts[v]+cursor[v]] = graph.NodeID(u)
			cursor[v]++
		}
	}
	return revVerts, revEdges
}

// pageRankEngine is a persistent worker pool that runs one PageRank
// power-iteration step per call to iterate, using the pull formulation
// over a reverse-CSR. The pool is created once (newPageRankEngine) and
// reused across every iteration, so the per-iteration goroutine spawn
// and pprof-label cost is paid once rather than per iteration — the
// dominant overhead the naive fan-out/join design suffered on the
// short, memory-bound SpMV step.
//
// Pull formulation. For every live vertex v,
//
//	next[v] = baseShare + damping * Σ_{u ∈ in(v)} cur[u] / outdeg[u]
//
// where in(v) are the in-neighbours of v listed in revEdges. Each v
// writes only next[v], so workers operate on disjoint output ranges
// with zero write contention.
//
// Determinism. The summation order for each v is the fixed reverse-CSR
// order revEdges[revVerts[v]:revVerts[v+1]], independent of the worker
// that handles v and of the worker count. Because
// pageRankBuildReverseStructure scatters in-neighbours in increasing
// source-id order — the same order in which the serial push path
// accumulates them — the per-vertex float sum is identical to the
// serial push result down to the last bit.
//
// The returned L1 DELTA is weaker, and deliberately so. The per-worker
// partial deltas are reduced in fixed worker-id order, which makes the
// result deterministic FOR A GIVEN WORKER COUNT — the same graph and
// the same count always return the same bits. It is NOT identical
// across counts: the number of partials changes with the worker count
// and floating-point addition is not associative, so the last bits
// differ. MEASURED on one pair of consecutive iterate vectors, the
// sequential reduction and equal-range reductions over 2, 3, 4, 8 and
// 10 ranges gave five different values spanning 73 ULP, about 1e-14
// relative (rmp #2605).
//
// The consequence is bounded rather than absent. The delta drives the
// convergence test, so a differing delta can in principle straddle the
// tolerance and change the ITERATION COUNT — and therefore the returned
// scores — across worker counts. How unlikely that is was measured, not
// assumed: 17 280 serial-versus-parallel comparisons (40 seeds x 4
// dampings x 9 tolerances x 12 worker counts) produced ZERO
// divergences, as did a 400-seed scenario sweep of its own 1 600,
// consistent with the roughly 1e-13-per-run estimate. Callers that need
// a bit-reproducible score vector across differing worker counts should
// pin GOMAXPROCS rather than rely on the tolerance never being
// straddled.
//
// Load balancing. Vertex ranges are partitioned by approximately equal
// in-edge count, not equal vertex count. On power-law graphs a handful
// of hub vertices hold a large fraction of all in-edges, so equal-
// vertex chunks would be grossly imbalanced and the hub-heavy worker
// would gate the barrier. Edge-balanced contiguous ranges keep the
// per-worker work even while preserving the increasing-v order that the
// determinism argument relies on.
//
// One gather per in-edge (rmp #2880). The pull sum's addend for source u
// is damping*cur[u]/float64(outdeg[u]). Rather than gather cur[u] and
// outdeg[u] per in-edge, the worker that writes next[v] also writes
// contribNext[v] = damping*next[v]/float64(outdeg[v]) — a sequential
// store — and the next iteration gathers that one value per in-edge. The
// stored addend is computed by the same multiply-then-divide on the same
// operands as the per-edge form, and the Go compiler fuses only a
// multiply into an add, never into a divide, so every addend and the
// summation order are unchanged and the scores stay bit-identical.
//
// Complexity: O(V + E) work per iterate call, O(workers) extra space plus
// the two caller-supplied n-length contribution vectors.
type pageRankEngine struct {
	ctx      context.Context //nolint:containedctx // per-run cancellation scope for the worker fan-out; pageRankEngine is constructed inside a single PageRank call and discarded with it, so the context never outlives the call
	done     chan int        // fan-in: each worker reports its index on completion
	quit     chan struct{}
	revVerts []uint64
	revEdges []graph.NodeID
	bounds   []int           // edge-balanced chunk boundaries, len workers+1
	deltas   []float64       // per-worker partial L1 delta
	start    []chan struct{} // fan-out: one private signal channel per worker

	// Per-iteration shared inputs, set by iterate before releasing workers.
	next, cur []float64
	isLive    []bool
	outdeg    []uint32

	// contribCur[u] is the pull addend damping*cur[u]/outdeg[u] of the
	// current iterate (0 when outdeg[u] == 0); runRange writes the next
	// iterate's addends into contribNext, and iterate swaps the two.
	contribCur, contribNext []float64

	workers   int
	baseShare float64
	damping   float64
}

// newPageRankEngine builds the edge-balanced partition and launches the
// persistent worker goroutines. close must be called to terminate them.
// With workers == 1 no goroutine is started: iterate runs the single range
// inline on the caller. contribA and contribB are two distinct n-length
// vectors the engine uses as its contribution buffers for the run; their
// contents on entry are irrelevant, and [pageRankEngine.seedContrib] must
// be called before the first iterate.
func newPageRankEngine(ctx context.Context, workers int, revVerts []uint64, revEdges []graph.NodeID, n int, contribA, contribB []float64) *pageRankEngine {
	e := &pageRankEngine{
		ctx:         ctx,
		workers:     workers,
		revVerts:    revVerts,
		revEdges:    revEdges,
		contribCur:  contribA[:n],
		contribNext: contribB[:n],
		deltas:      make([]float64, workers),
		start:       make([]chan struct{}, workers),
		done:        make(chan int, workers),
		quit:        make(chan struct{}),
	}
	e.bounds = edgeBalancedBounds(revVerts, n, workers)
	if workers == 1 {
		return e
	}
	for w := 0; w < workers; w++ {
		e.start[w] = make(chan struct{})
		go e.worker(w)
	}
	return e
}

// edgeBalancedBounds partitions [0, n) into workers contiguous vertex
// ranges with approximately equal in-edge counts, returning the
// workers+1 boundary offsets (bounds[0]=0, bounds[workers]=n). The
// partition uses the reverse-CSR prefix sums (revVerts) so each range's
// in-edge total is revVerts[hi]-revVerts[lo].
//
// The boundary scan advances a single cursor v monotonically, so the
// returned offsets are non-decreasing. On a graph dominated by one
// very-high-in-degree hub, several boundaries may collapse to the same
// v, leaving some workers an empty range (lo == hi); that is harmless —
// an empty range writes no next[v] and contributes zero delta.
func edgeBalancedBounds(revVerts []uint64, n, workers int) []int {
	bounds := make([]int, workers+1)
	bounds[workers] = n
	if n == 0 || workers <= 1 {
		return bounds
	}
	totalEdges := revVerts[n]
	v := 0
	for w := 1; w < workers; w++ {
		// Target cumulative in-edges at this boundary. The cursor v only
		// advances (revVerts is non-decreasing), so bounds stay sorted.
		target := uint64(w) * totalEdges / uint64(workers)
		for v < n && revVerts[v] < target {
			v++
		}
		bounds[w] = v
	}
	return bounds
}

// seedContrib fills contribCur with the addends of the initial iterate
// cur. It runs once per run, before the first iterate, on the caller.
func (e *pageRankEngine) seedContrib(cur []float64, outdeg []uint32, damping float64) {
	contrib := e.contribCur
	for u := range contrib {
		if outdeg[u] == 0 {
			contrib[u] = 0
			continue
		}
		contrib[u] = damping * cur[u] / float64(outdeg[u])
	}
}

// worker is the persistent loop: park on start, run the assigned range,
// report on done; exit on quit.
func (e *pageRankEngine) worker(w int) {
	pprof.Do(e.ctx, pprof.Labels("component", "pagerank-pull", "worker", fmt.Sprintf("%d", w)), func(context.Context) {
		for {
			select {
			case <-e.quit:
				return
			case <-e.start[w]:
				e.runRange(w)
				e.done <- w
			}
		}
	})
}

// runRange computes next[v] for every v in worker w's edge-balanced
// range and accumulates the partial L1 delta into e.deltas[w].
func (e *pageRankEngine) runRange(w int) {
	lo, hi := e.bounds[w], e.bounds[w+1]
	next, cur := e.next, e.cur
	isLive, outdeg := e.isLive, e.outdeg
	contribCur, contribNext := e.contribCur, e.contribNext
	revVerts, revEdges := e.revVerts, e.revEdges
	baseShare, damping := e.baseShare, e.damping
	var localDelta float64
	// Both delta contributions take the magnitude through math.Abs rather
	// than a sign branch (rmp #2869). math.Abs is a compiler intrinsic on
	// arm64 and amd64 — it clears the sign bit — so the accumulated value
	// is bit-identical to the branch for every float64, including -0.0,
	// the infinities and NaN, while removing a per-node, per-iteration
	// branch the predictor cannot learn from the data.
	for v := lo; v < hi; v++ {
		if !isLive[v] {
			// next[v] becomes 0; its delta contribution is |0 - cur[v]|.
			localDelta += math.Abs(cur[v])
			next[v] = 0
			contribNext[v] = 0
			continue
		}
		sum := baseShare
		for k := revVerts[v]; k < revVerts[v+1]; k++ {
			sum += contribCur[revEdges[k]]
		}
		next[v] = sum
		// The addend v contributes to the next iteration, computed exactly
		// as the per-edge form would compute it from cur (rmp #2880).
		if d := outdeg[v]; d != 0 {
			contribNext[v] = damping * sum / float64(d)
		} else {
			contribNext[v] = 0
		}
		localDelta += math.Abs(sum - cur[v])
	}
	e.deltas[w] = localDelta
}

// iterate runs one power-iteration step across the worker pool and
// returns the deterministic L1 delta ||next - cur||_1.
func (e *pageRankEngine) iterate(next, cur []float64, isLive []bool, outdeg []uint32, baseShare, damping float64) float64 {
	e.next, e.cur = next, cur
	e.isLive, e.outdeg = isLive, outdeg
	e.baseShare, e.damping = baseShare, damping
	if e.workers == 1 {
		// Inline single worker: one partial, so the delta is the sequential
		// sum the serial push path computes.
		e.runRange(0)
		e.contribCur, e.contribNext = e.contribNext, e.contribCur
		return e.deltas[0]
	}
	// Release every worker on its private channel, then wait for all to
	// report. The per-worker start[w]/done rendezvous is the per-iteration
	// barrier; private start channels pin each fixed range to its worker
	// so no worker can steal a second range within one iteration.
	for w := 0; w < e.workers; w++ {
		e.start[w] <- struct{}{}
	}
	for w := 0; w < e.workers; w++ {
		<-e.done
	}
	e.contribCur, e.contribNext = e.contribNext, e.contribCur
	// Reduction of the partial deltas in fixed worker-id order. That makes the
	// result deterministic for a GIVEN worker count; it is not identical across
	// counts, because the number of addends changes with the count and
	// floating-point addition is not associative. See the Determinism section of
	// [PageRank] for the measured spread and its bounded consequence (rmp #2605).
	var delta float64
	for w := 0; w < e.workers; w++ {
		delta += e.deltas[w]
	}
	return delta
}

// close terminates the worker pool. It is safe to call exactly once.
func (e *pageRankEngine) close() { close(e.quit) }

// Element sizes, in bytes, of the working arrays the store-backed entry
// points of this package declare to a working set.
const (
	stateWord = 8 // int, uint64, float64, graph.NodeID on 64-bit targets
	stateHalf = 4 // int32, uint32
	stateFlag = 1 // bool
)

// PageRankStore is [PageRankCtx] over the outgoing projection of the paged
// store, built from src through filter and run under the shared budget
// (D11a). Ranks are indexed by store node id.
//
// Working state reserved before the run, as an upper bound that assumes the
// parallel pull path: the live flags (n bytes), out-degrees (4n bytes), the
// result and iteration vectors (8n bytes each), the structure-only reverse
// CSR (8(n+1) + 8 bytes per arc) with its scatter cursor (8n bytes), and the
// two contribution vectors (8n bytes each).
//
// Errors: search.ErrNoBudget for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's
// errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [PageRankCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func PageRankStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account, opts PageRankOptions) (ranks []float64, iterations int, err error) {
	err = storeproj.Run(ctx, src, filter, storeproj.Outgoing, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, e := storeproj.Dims(c)
			ws.Array(n, stateFlag+stateHalf+6*stateWord)
			ws.Array(1, stateWord)
			ws.Array(e, stateWord)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			ranks, iterations, rerr = PageRankCtx(ctx, c, opts)
			return rerr
		})
	if err != nil {
		return nil, 0, err
	}
	return ranks, iterations, nil
}
