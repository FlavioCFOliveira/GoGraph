package exec

// parallel_scan_project.go — ParallelScanProject operator (#1682).
//
// ParallelScanProject is a morsel-parallel leaf operator that fuses a full-node
// scan with its downstream Filter and (scalar) Projection and runs them on up to
// GOMAXPROCS worker goroutines. It is the general-scan counterpart of
// [ParallelCountScan] (#1672): where ParallelCountScan serves only a group-by-less
// count, ParallelScanProject serves `MATCH (n) [WHERE …] RETURN <scalar items>`
// by pushing the filter and projection INTO each worker.
//
// # Why no per-row channel
//
// An earlier attempt funnelled every scanned NodeID through a single
// `chan expr.Value` to a serial downstream Filter/Project consumer. The per-row
// channel serialised the whole pipeline and benchmarked as a ~2x regression. This
// operator removes that funnel entirely: each worker owns a PRIVATE sub-plan
// (morsel scan → Filter → Project) and accumulates its result rows in a private
// buffer. Only whole per-worker result slices cross a goroutine boundary, so the
// hot path is channel-free and lock-free per row.
//
// # Architecture
//
// Init collects every live NodeID once, on the calling goroutine (identical to
// AllNodesScan.Init / ParallelCountScan.Init — the ONLY phase that touches graph
// state), splits the owned slice into disjoint morsels of [DefaultMorselSize]
// IDs, and launches the workers. Each worker then drives its own sub-plan over
// the morsels it dequeues from a pre-filled bounded work channel, deep-copying
// every result row into a private []Row buffer.
//
// The sub-plans come from the supplied [SubplanFactory], and WHERE each call runs
// matters. Before it constructs this operator at all, the caller (cypher's
// tryBuildParallelScanProject) builds ONE PROBE sub-plan on its own goroutine —
// with the same builder the factory wraps, over an empty morsel — and closes it.
// That probe is what populates the caller's output schema and surfaces a build
// error while everything is still single-threaded. Every subsequent build is a
// factory call made by a WORKER, on the goroutine that will drive the returned
// operator — once per worker when that operator implements [morselRebinder], once
// per morsel otherwise (see runWorker). The factory is therefore called
// concurrently by design, and every build-time write it performs must land in
// PER-WORKER state — which is exactly what cypher's buildOpts.forWorker exists to
// provide.
//
// This paragraph used to claim the opposite: that the factory ran only on the
// calling goroutine, before any worker launched, so build-time writes stayed
// single-threaded. That was false, and the false claim is what let a shared
// *exec.Profiler reach the workers — forWorker copied the pointer, and every
// worker appended to the same unsynchronised slice inside it (rmp #2664).
//
// The first call to Next joins every worker synchronously via wg.Wait on the
// caller's goroutine, then concatenates the per-worker buffers and streams them.
// The happens-before edge (worker return → wg.Done → wg.Wait) makes the read of
// each worker's buffer race-free with no additional synchronisation. Because the
// join and the streaming run on the goroutine that drives Next, no worker
// goroutine outlives the statement — wg.Wait joins every one of them before Next
// returns. (This used to say the engine drives Next inside the graph's
// visibility-barrier RLock, lpg.Graph.View; rmp #2344 removed that reader and a
// read takes no barrier, so the join — not a lock — is what bounds the workers.)
//
// # Result multiset
//
// A full-node scan is unordered, so concatenating the per-worker result slices
// yields the same MULTISET as the serial AllNodesScan → Filter → Project
// pipeline. Filter's three-valued logic (NULL drops the row) is a per-value
// predicate independent of partition order, and the projection items are scalar
// (no aggregation, DISTINCT, ordering, or row reshaping — the planner refuses to
// fuse those shapes), so partition boundaries never change the multiset. A
// downstream Sort / Distinct / aggregation operator above this leaf still
// receives the full multiset and produces its ordered/deduplicated/aggregated
// result correctly.
//
// # Budget of one worker
//
// At a governor budget of one worker the leaf spawns no worker. When its node
// source offers the serial plan it replaces ([serialPlanner]) it runs that plan
// and, if the budget was known before the walk, collects nothing; otherwise it
// drives its one sub-plan over the morsels from Next and streams the rows without
// materialising them (rmp #2209).
//
// # Bounded resources
//
// At most min(GOMAXPROCS, morselCount) workers. The work channel is buffered to
// the morsel count and pre-filled, so no goroutine blocks sending work. No
// goroutine leak: every worker exits when the work channel drains, the sub-plan
// errors, or ctx is cancelled, and Close cancels then joins any worker that a
// never-called (or partially drained) Next left running.
//
// # Cancellation
//
// Workers check ctx.Err between morsels; the sub-plan operators check ctx.Err in
// their own Next loops. Next checks ctx.Err before joining and while streaming.
//
// # Concurrency contract
//
// ParallelScanProject is NOT safe for concurrent use (the caller drives
// Init/Next/Close from a single goroutine).

import (
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// ErrScanBudget reports that a [ParallelScanProject] stopped at the budget of
// [ParallelScanProject.WithResultBudget]: it follows the rows made until then, so that
// no operator takes them for all there are (rmp #4136).
var ErrScanBudget = errors.New("exec: parallel scan stopped at its budget of rows or bytes")

// errBudgetReached is what a worker returns from runMorsel once the fleet-wide budget is
// exceeded. runFeed keeps the rows made so far and records the stop in op.cut.
var errBudgetReached = errors.New("exec: parallel scan result budget reached")

// SubplanFactory builds an independent physical sub-plan that scans exactly the
// NodeIDs in morsel and applies the fused Filter/Projection over them. Each call
// must return a fresh operator tree that shares NO mutable state with any other
// call's tree (the planner achieves this with a per-worker schema map and a
// per-worker buildOpts copy whose lazily-written fields are zeroed). The morsel
// slice is owned by the caller (ParallelScanProject) and is read-only for the
// lifetime of the returned operator; the factory must not retain or mutate it
// beyond feeding it to the morsel scan leaf.
//
// The returned operator is driven Init → Next* → Close by exactly one worker
// goroutine. It must honour the standard [Operator] lifecycle.
//
// The factory is called on the worker goroutine that will drive the operator it
// returns — once per morsel, or once per worker when that operator implements
// [morselRebinder] (rmp #2209) — so an implementation must be safe to call
// concurrently and must not write to any state shared with another call.
type SubplanFactory func(morsel []graph.NodeID) (Operator, error)

// ParallelScanProject is a Volcano leaf operator that partitions a full-node
// scan into morsels, runs an independent fused scan→filter→project sub-plan per
// morsel on up to GOMAXPROCS workers, and emits the concatenated per-worker
// result rows. The output schema is the projection's output schema (set by the
// factory's Project), so this operator's rows are ready for the engine's final
// column passthrough.
//
// ParallelScanProject is NOT safe for concurrent use.
type ParallelScanProject struct {
	g           nodeWalker
	ctx         context.Context //nolint:containedctx // stored for per-Next ctx check
	initErr     error           // error captured during Init (e.g. cancellation, factory build)
	factory     SubplanFactory
	gov         *ParallelGovernor  // adaptive worker-budget governor (nil = unbounded)
	cancel      context.CancelFunc // cancels the worker context
	trap        *panicTrap         // of the workers of this run; set by Init
	workErr     chan error
	estimateRow func(Row) int64

	// results holds one private result buffer per worker, each a list of packed
	// row batches; read only after wg.Wait. batches is their concatenation in
	// worker order, streamed by Next through (bi, pos).
	results [][]rowBatch
	batches []rowBatch

	// Inline streaming state (budget == 1; rmp #2209). When the governor grants a
	// single worker the leaf spawns none: Next drives the worker's sub-plan over
	// the morsels in order and returns its rows directly, as the serial pipeline
	// does, so nothing is materialised. morsels/mi are the morsel list and the
	// next one to start; sub/rb are the sub-plan and its rebinder; live is set
	// while sub is initialised over a morsel it has not yet exhausted; tally and
	// stopped carry the result budget; hint is the row bound for rowCountHint.
	inline    bool
	morsels   [][]graph.NodeID
	mi        int
	sub       Operator
	rb        morselRebinder
	live      bool
	tally     budgetTally
	stopped   bool
	hint      int
	inlineErr error // a sub-plan build error on the inline path, surfaced by Next

	// serial is the source's serial plan, run instead of any morsel machinery
	// when the budget is one worker and the source offers one ([serialPlanner]).
	serial Operator

	// storageReads accumulates the node references the workers consumed, for
	// [ParallelScanProject.storageAccesses] (rmp #2762). It is folded once per
	// MORSEL in [ParallelScanProject.runMorsel] and never once per row — the same
	// discipline [budgetTally] enforces on the result-budget counters, and for the
	// same measured reason.
	storageReads atomic.Int64

	// Streaming window (rmp #3228): set by [ParallelScanProject.WithStreamWindow]
	// for a streamed read; see parallel_scan_window.go.
	win windowState

	wg         sync.WaitGroup
	morselSize int
	bi         int // cursor: index into batches
	pos        int // cursor: row within batches[bi]
	// Result-memory budget (#1830). maxRows/maxBytes mirror the engine's
	// per-query MaxResultRows / MaxResultBytes (0 = unbounded). Without them the
	// morsel workers would materialise the ENTIRE projected result set before
	// Next hands the first row to the drain layer, so the drain's incremental
	// caps — which do protect the serial (lazy Volcano) path — could not bound
	// peak memory on the parallel path: an untrusted client could force a
	// multi-gigabyte resident allocation regardless of the 1 GiB default byte
	// budget. sharedRows/sharedBytes are the fleet-wide running totals against
	// which the workers reconcile, so accumulation stops at ~the budget (plus a
	// bounded per-worker overshoot) instead of the whole set. estimateRow is the
	// engine's own coarse row-size estimate, injected so the worker's byte
	// accounting matches the drain's exactly.
	//
	// The reconciliation is BATCHED (#2649): each worker charges rows into a
	// private [budgetTally] and touches sharedRows/sharedBytes only once per
	// flushRows rows (or flushBytes bytes), not once per row. flushRows and
	// flushBytes are computed in Init, after the worker count is known, and are
	// read-only for the workers' whole lifetime. See [ParallelScanProject.flushBudget]
	// for why the batch is charged AFTER the rows are produced and never reserved
	// in advance.
	maxRows     int64
	maxBytes    int64
	flushRows   int64 // per-worker row batch; 0 disables the row dimension
	flushBytes  int64 // per-worker byte batch; 0 disables the byte dimension
	sharedRows  atomic.Int64
	sharedBytes atomic.Int64
	cut         atomic.Bool // a worker stopped at the budget

	mem      windowMemory   // of the rows in the window
	fallback SubplanFactory // for alone; nil: a refusal of memory ends the scan
	alone    bool           // memory was refused: no workers from now on

	entered bool // true once Init registered with the governor, so Close calls gov.Leave exactly once
	// idBuf holds the collected input that the morsels slice, taken from the
	// governor's pool; Close returns it once the workers have finished (rmp #3193).
	idBuf  *idBuf
	joined bool // true once the workers have been joined
}

// WithResultBudget bounds the rows the operator makes before its first Next, without
// [ParallelScanProject.WithStreamWindow]: beyond maxRows rows or maxBytes bytes it emits the
// rows made until then and ends with [ErrScanBudget]. The engine does not use it, as its
// scans stream: an operator above the leaf needs every row (rmp #4136).
//
// The morsel workers stop accumulating once the fleet-wide total exceeds maxRows or
// maxBytes, which bounds the peak memory of the parallel path (#1830).
// maxRows/maxBytes of 0 leave that dimension unbounded (the engine convention);
// estimateRow is the engine's coarse per-row byte estimate and may be nil to
// disable byte-budget enforcement. It returns op for chaining and must be called
// before Init. When neither bound is set the operator behaves exactly as before
// (full materialisation), so the result multiset is unchanged under budget.
//
// # Overshoot bound
//
// The budget is enforced by W workers that each accumulate PRIVATELY and
// reconcile with the fleet-wide total in batches (#2649), so the shared total
// lags the true produced count and the operator emits slightly MORE than the
// cap. That is deliberate and is what keeps the cap error correct: see
// [ParallelScanProject.flushBudget]. The excess is bounded, and the bound is
// part of this method's contract.
//
// Write W for the worker count [ParallelGovernor.Enter] returned, Fr for
// op.flushRows, Fb for op.flushBytes, and S_max for the largest single-row
// value estimateRow can return. Then the operator materialises at most:
//
//	rows  <= maxRows  + W*Fr
//	bytes <= maxBytes + W*Fb + W*S_max
//
// because a worker holds at most Fr rows (Fb + S_max bytes) unpublished, and
// every worker stops at its first flush that observes the shared total over the
// cap — so at most one further batch per worker can land after the crossing.
//
// Init sizes the batches CAP-RELATIVELY, never as an absolute chunk:
//
//	Fr = clamp(maxRows  / (16*W), 1, morselSize)
//	Fb = clamp(maxBytes / (16*W), 1, execMemChargeChunk)
//
// Hence W*Fr <= max(W, maxRows/16) and W*Fb <= max(W, maxBytes/16): whenever the
// divisor does not clamp to 1 — that is, whenever the cap is at least 16*W — the
// batching adds AT MOST 6.25% of the configured cap, for every W and every cap.
// Below that (a cap smaller than 16*W, e.g. maxRows=100 with W=10) the clamp
// pins Fr to 1 and the bound degenerates to maxRows + W, which is byte-for-byte
// the per-row overshoot this operator had before the batching existed. The
// batching therefore never loosens a small budget a caller deliberately set: it
// adds 6.25% of a large cap, or nothing at all to a small one.
//
// The morselSize and execMemChargeChunk ceilings only ever TIGHTEN these bounds
// (they bind exactly when maxRows/(16*W) already exceeds them), so the 6.25%
// figure holds with them in place.
func (op *ParallelScanProject) WithResultBudget(maxRows, maxBytes int64, estimateRow func(Row) int64) *ParallelScanProject {
	op.maxRows = maxRows
	op.maxBytes = maxBytes
	op.estimateRow = estimateRow
	return op
}

// budgetFlushDivisor sets how finely a worker's private batch divides the
// configured cap: each of the W workers holds at most cap/(budgetFlushDivisor*W)
// before publishing, so the fleet's unpublished total is at most
// cap/budgetFlushDivisor — one sixteenth, i.e. 6.25%, of whichever cap is set.
const budgetFlushDivisor = 16

// execMemChargeChunk is the ceiling on a worker's private BYTE batch. It equals
// cypher's globalMemChargeChunk — the granularity at which Result.materialize
// flushes its estimate to the engine-wide counter — deliberately, so the module
// reconciles result bytes at ONE granularity wherever it batches them. package
// exec cannot import package cypher (cypher imports exec), so the value is
// restated here rather than shared; the two must be changed together.
const execMemChargeChunk int64 = 1 << 20 // 1 MiB

// budgetTally is one worker's PRIVATE accumulation of the rows and bytes it has
// produced since it last reconciled with the operator's fleet-wide totals. It
// lives in [ParallelScanProject.runWorker]'s frame — never as a field on the
// operator — so charging a row touches nothing outside this goroutine's own
// stack. That is the whole point of the type: before #2649 every produced row
// bumped two process-shared atomics, which measured at 18.9% of flat CPU and
// stopped the operator scaling past four workers entirely.
//
// The configuration fields are copies, read out of the operator ONCE per worker
// before its first morsel. That read is deliberately hoisted: op.maxRows,
// op.maxBytes, op.sharedRows and op.sharedBytes occupy the same 32 contiguous
// bytes of the operator, so reading a config field per row would pull in the
// very cache line the two atomics dirty. Reading them once per worker removes
// that line from the row loop altogether.
type budgetTally struct {
	// estimateRow is the engine's coarse per-row byte estimate, or nil when the
	// byte dimension is off. It is the drain layer's own estimator, so the two
	// accountings agree exactly.
	estimateRow func(Row) int64

	rows  int64 // rows produced since the last flush
	bytes int64 // estimated bytes produced since the last flush

	flushRows  int64 // flush once rows reaches this (0 = row dimension off)
	flushBytes int64 // flush once bytes reaches this (0 = byte dimension off)
}

// newBudgetTally returns one worker's private tally, reading every budget
// parameter out of op exactly once. Call it on the worker goroutine, before its
// first morsel; op's budget fields are written before any worker starts (in
// WithResultBudget and Init) and never afterwards, so the read is race-free.
func (op *ParallelScanProject) newBudgetTally() budgetTally {
	t := budgetTally{flushRows: op.flushRows, flushBytes: op.flushBytes}
	if t.flushBytes > 0 {
		t.estimateRow = op.estimateRow
	}
	return t
}

// chargeBudget records one produced row in the worker's PRIVATE tally and
// reports whether that tally has reached its flush threshold. It performs no
// shared access whatsoever — no atomic, no field read on op — so it costs a
// register increment and a predictable branch per row.
//
// It always charges BOTH active dimensions before returning, even when the row
// dimension alone has hit its threshold. Returning early on the row threshold
// would leave that row's bytes uncharged forever and make the byte total a
// permanent under-count.
func (t *budgetTally) chargeBudget(row Row) bool {
	over := false
	if t.flushRows > 0 {
		t.rows++
		over = t.rows >= t.flushRows
	}
	if t.estimateRow != nil {
		t.bytes += t.estimateRow(row)
		if t.bytes >= t.flushBytes {
			over = true
		}
	}
	return over
}

// flushBudget publishes the worker's private tally to the fleet-wide running
// totals — ONE atomic Add per active dimension, per BATCH, rather than two per
// row — and reports whether the fleet is now over the engine's result budget.
// When it returns true the worker stops accumulating and the operator emits only
// the bounded prefix gathered so far. It never drops a row while under budget,
// so the result multiset is unchanged when the budget is not exceeded.
//
// # Why the batch is POST-charged, and must never become a reservation
//
// The obvious way to batch a shared counter is to PRE-CHARGE: reserve a batch up
// front, spend it locally, reserve again. That is what both reference engines do
// — Neo4j's ExecutionContextMemoryTracker decrements a thread-confined long and
// touches the shared pool only on refill, and Memgraph's SharedQuota takes one
// CAS per limit/(4*workers) rows. Reserving makes the shared total an
// OVER-estimate, so those engines fail EARLY: they may reject a query that would
// in fact have fitted. For them that is the safe direction, because their
// counter is the thing that produces the error.
//
// It is the WRONG direction here. A caller that counts the rows it takes against the
// same cap must see more than the cap:
//
//   - POST-charge (what this does): the shared total UNDER-estimates, workers
//     stop slightly LATE, the operator emits a prefix strictly LARGER than the
//     cap, and the caller's exact count trips the cap error.
//   - PRE-charge: the shared total OVER-estimates, workers stop EARLY, and the
//     operator refuses a scan that would have fitted.
//
// This is why chargeBudget counts rows that have already been produced and
// flushBudget publishes them afterwards. Do not "simplify" it into a
// reservation; the emitted prefix must overshoot the cap for the cap to be
// enforceable at all. [ParallelScanProject.WithResultBudget] states the bound on
// that overshoot.
func (op *ParallelScanProject) flushBudget(t *budgetTally) bool {
	over := false
	if t.rows > 0 {
		if op.sharedRows.Add(t.rows) > op.maxRows {
			over = true
		}
		t.rows = 0
	}
	if t.bytes > 0 {
		if op.sharedBytes.Add(t.bytes) > op.maxBytes {
			over = true
		}
		t.bytes = 0
	}
	return over
}

// setBudgetThresholds sizes the per-worker batches from the configured caps and
// the worker count, once, in Init. The sizing is CAP-RELATIVE, never an absolute
// chunk: an absolute chunk would silently loosen the guarantee for a caller who
// deliberately set a small budget, whereas clamp(cap/(16*W), 1, ceiling) yields a
// batch of 1 — byte-for-byte the pre-#2649 per-row behaviour — as soon as the cap
// falls below 16*W. See [ParallelScanProject.WithResultBudget] for the resulting
// overshoot bound.
func (op *ParallelScanProject) setBudgetThresholds(nWorkers int) {
	w := int64(nWorkers)
	if w < 1 {
		w = 1
	}
	op.flushRows = budgetChunk(op.maxRows, w, int64(op.morselSize))
	op.flushBytes = 0
	if op.estimateRow != nil {
		op.flushBytes = budgetChunk(op.maxBytes, w, execMemChargeChunk)
	}
}

// budgetChunk returns clamp(capacity/(budgetFlushDivisor*workers), 1, ceiling),
// or 0 when the dimension is unbounded (capacity <= 0, the engine convention).
func budgetChunk(capacity, workers, ceiling int64) int64 {
	if capacity <= 0 {
		return 0
	}
	if ceiling < 1 {
		ceiling = 1
	}
	chunk := capacity / (budgetFlushDivisor * workers)
	if chunk < 1 {
		chunk = 1
	}
	if chunk > ceiling {
		chunk = ceiling
	}
	return chunk
}

// NewParallelScanProject creates a ParallelScanProject over g whose per-worker
// fused sub-plans are built by factory. morselSize controls the chunk size per
// worker; pass 0 to use [DefaultMorselSize].
func NewParallelScanProject(g nodeWalker, factory SubplanFactory, morselSize int, gov *ParallelGovernor) *ParallelScanProject {
	if morselSize <= 0 {
		morselSize = DefaultMorselSize
	}
	return &ParallelScanProject{g: g, morselSize: morselSize, factory: factory, gov: gov}
}

// Init collects all node IDs on the calling goroutine, partitions them into
// morsels, and launches the workers. Each worker then BUILDS its own sub-plan —
// on its own goroutine, by calling the [SubplanFactory], once per worker or once
// per morsel (see runWorker) — drives it over the morsels it dequeues, and accumulates deep-copied result rows into its
// private buffer. Init builds no sub-plan itself; the single-threaded probe build
// that populates the caller's schema happens earlier still, in the caller (see
// the file header). The join and combine are deferred to the first Next call so
// every worker is joined on the Next goroutine, by wg.Wait — which, since rmp
// #2344 removed the engine's visibility-barrier reader, is what bounds the
// workers' lifetime.
func (op *ParallelScanProject) Init(ctx context.Context) error {
	if op.win.active {
		// An operator that runs its inner plan once for each outer row starts it again
		// without a Close, and a LIMIT leaves the workers of the window waiting. The
		// window is theirs until they end.
		op.cancel()
		op.wg.Wait()
	}
	op.ctx = ctx
	op.trap = new(panicTrap)
	// A re-Init drops the previous buffer rather than pooling it: workers of
	// the previous run may not have been joined yet.
	op.idBuf = nil
	op.joined = false
	op.bi, op.pos = 0, 0
	op.batches = nil
	op.results = nil
	op.inline = false
	op.morsels, op.mi = nil, 0
	op.live, op.stopped = false, false
	op.hint = 0
	op.inlineErr = nil
	op.win.reset()
	if op.serial != nil {
		_ = op.serial.Close()
		op.serial = nil
	}
	op.cancel = func() {}
	op.sharedRows.Store(0)
	op.sharedBytes.Store(0)
	op.cut.Store(false)

	// Register with the governor BEFORE collecting the input (rmp #2125), so a
	// concurrent leaf computing its budget during this walk already counts this
	// one. Guarded by op.entered so a re-Init does not register twice; Close
	// deregisters.
	if !op.entered {
		op.gov.register()
		op.entered = true
	}

	// A budget of one worker, known before the walk, runs the source's serial
	// plan and collects nothing (rmp #2209, #2125); see [serialPlanner].
	if op.gov.budget(0) == 1 {
		if done, err := op.runSerialPlan(ctx, true); done {
			return err
		}
	}

	// A source scanned by id ranges collects no id at all: each worker scans
	// the ranges it takes with its own cursor (task 3451).
	rm, rerr := rangeMorselsOf(ctx, op.g, op.morselSize)
	if rerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelScanProject init: %w", rerr)
		return op.initErr
	}

	// A streamed read collects no id up front: its walk feeds the workers one
	// morsel at a time, through the bounded window (rmp #3228).
	if op.alone {
		op.startAlone(rm, 0)
		return nil
	}
	if op.win.enabled {
		return op.startWindowed(ctx, rm)
	}
	if rm != nil {
		return op.startRanged(ctx, rm)
	}

	// Collect all NodeIDs on the calling goroutine (same pattern as
	// AllNodesScan.Init). This is the ONLY phase that touches graph state before
	// the workers run; each worker's morsel scan reads only its immutable
	// sub-slice of this owned slice.
	buf, abandoned, cerr := collectNodeIDs(ctx, op.g, op.gov, true)
	if cerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelScanProject init cancelled: %w", cerr)
		return op.initErr
	}
	if abandoned {
		// Peers registered during the walk and the budget fell to one: run the
		// serial plan rather than finish collecting (rmp #2125).
		_, err := op.runSerialPlan(ctx, true)
		return err
	}
	op.idBuf = buf
	nodeIDs := buf.ids
	if len(nodeIDs) == 0 {
		// Nothing to scan: zero result rows, no workers.
		return nil
	}

	morsels := splitMorsels(nodeIDs, op.morselSize)

	// Adaptive worker budget: divide the GOMAXPROCS pool by the number of
	// parallel leaves in flight across all concurrent queries, so N concurrent
	// scans don't each spawn GOMAXPROCS workers (#1705). The leaf registered at
	// the top of Init (#2125); the budget reads the in-flight count as it stands
	// now, after the walk.
	nWorkers := op.gov.budget(len(morsels))
	metrics.IncCounter(metricParallelScanProjectEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelScanProjectSerial, 1)
	}

	// Size the per-worker budget batches now that W is known, and before the
	// first worker starts — the `go` statement below is the happens-before edge
	// that publishes them, so no worker can observe a stale threshold (#2649).
	op.setBudgetThresholds(nWorkers)

	// Budget==1 inline streaming (rmp #2209): one worker over every morsel gains
	// nothing from a goroutine, and materialising its whole result before the
	// first Next costs a row copy and its garbage collection that the serial
	// pipeline never pays. Next drives the sub-plan directly instead, so the
	// leaf streams exactly as the serial pipeline does. The rows, their order
	// and the result budget's bounded prefix are those of the one-worker path.
	//
	// The sub-plan is built here, over the first morsel, so rowCountHint can ask
	// it whether it emits one row per node before the drain begins. A build error
	// is surfaced by Next, as a worker's would be.
	if nWorkers == 1 {
		// Concurrent leaves registered during the walk: the serial plan still
		// beats the morsel path, the walk notwithstanding.
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
		op.inline = true
		op.morsels = morsels
		op.hint = len(nodeIDs)
		op.tally = op.newBudgetTally()
		op.sub, op.rb, op.inlineErr = op.subFor(op.sub, op.rb, morsels[0])
		return nil
	}

	// Bounded work channel pre-filled with every morsel (cap == morsel count),
	// so no send blocks and the channel is closed before any worker starts.
	workCh := make(chan []graph.NodeID, len(morsels))
	for _, m := range morsels {
		workCh <- m
	}
	close(workCh)

	wCtx, cancel := readfail.WithCancel(ctx)
	op.cancel = cancel
	trap := newPanicTrap(cancel)
	op.trap = trap
	op.results = make([][]rowBatch, nWorkers)
	op.workErr = make(chan error, nWorkers)
	op.wg.Add(nWorkers)

	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			trap.run(wCtx, pprof.Labels("component", "cypher-parallel-scan-project", "worker", fmt.Sprintf("%d", i)), func(ctx context.Context) {
				rows, err := op.runWorker(ctx, workCh)
				if err != nil {
					select {
					case op.workErr <- err:
					default:
					}
					return
				}
				op.results[i] = rows
			})
		}()
	}
	return nil
}

// startRanged runs the materialised leaf over a source scanned by id ranges
// (task 3451): the governor budget is sized by the range count; at a budget of
// one the serial plan runs when the source offers one, and otherwise every
// worker — one at least — takes ranges in ascending order, scans each with its
// own cursor into its own buffer and drives its sub-plan over it, exactly as
// over a collected morsel. No goroutine holds more than one range of ids.
func (op *ParallelScanProject) startRanged(ctx context.Context, rm *nodeRangeMorsels) error {
	if rm.n == 0 {
		return nil // nothing to scan: zero result rows, no workers
	}
	nWorkers := op.gov.budget(rm.count())
	metrics.IncCounter(metricParallelScanProjectEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelScanProjectSerial, 1)
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
	}
	op.setBudgetThresholds(nWorkers)

	wCtx, cancel := readfail.WithCancel(ctx)
	op.cancel = cancel
	trap := newPanicTrap(cancel)
	op.trap = trap
	op.results = make([][]rowBatch, nWorkers)
	op.workErr = make(chan error, nWorkers)
	op.wg.Add(nWorkers)
	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			trap.run(wCtx, pprof.Labels("component", "cypher-parallel-scan-project", "worker", fmt.Sprintf("%d", i), "mode", "ranges"), func(ctx context.Context) {
				f := rm.feed()
				rows, err := op.runFeed(ctx, func(ctx context.Context) ([]graph.NodeID, bool, error) {
					ids, _, ok, err := f.nextMorsel(ctx)
					return ids, ok, err
				})
				if err != nil {
					select {
					case op.workErr <- err:
					default:
					}
					return
				}
				op.results[i] = rows
			})
		}()
	}
	return nil
}

// runWorker dequeues morsels and drives the fused sub-plan over each, appending
// deep-copied result rows to the worker's private buffer. It returns the
// accumulated rows or the first error (sub-plan build/exec error or ctx
// cancellation). The morsel sub-slices it reads are immutable; the buffer it
// returns is owned solely by this worker until the caller joins via wg.Wait.
//
// The sub-plan is built ONCE per worker when the factory's operator implements
// [morselRebinder] — re-pointed at each further morsel and initialised again — and
// once per morsel otherwise (rmp #2209). A GOMAXPROCS=1 profile of the 200 000-row
// labelled projection put the parallel leaf's single-core loss in exactly this
// per-morsel cycle — a fresh scan id buffer, id boxer and operator chain, a
// per-morsel row slice copied a second time into the worker buffer — and in the
// garbage collection its 6.9x byte volume drove, not in the factory's own CPU.
func (op *ParallelScanProject) runWorker(ctx context.Context, workCh <-chan []graph.NodeID) ([]rowBatch, error) {
	return op.runFeed(ctx, func(context.Context) ([]graph.NodeID, bool, error) {
		m, ok := <-workCh
		return m, ok, nil
	})
}

// runFeed is a worker's body over any morsel feed: next returns the worker's
// next non-empty morsel, false once there is none, or an error. See
// [ParallelScanProject.runWorker].
func (op *ParallelScanProject) runFeed(ctx context.Context, next func(context.Context) ([]graph.NodeID, bool, error)) ([]rowBatch, error) {
	// out is a list of packed batches rather than one growing []Row: a contiguous
	// buffer re-grows by ~1.25x per step once large, which allocated about five
	// times the final row-header size and copied every header several times, and
	// the multi-worker join then copied every header once more into a
	// concatenation. A batch stores its rows' values flat, so no row header is
	// stored at all; Next slices each row out of the batch on demand.
	var out []rowBatch
	// slab is the worker's value arena, shared by every batch it fills; see
	// [ParallelScanProject.runMorsel].
	var slab []expr.Value
	// One private budget tally per worker, in THIS goroutine's frame. Every
	// budget parameter the row loop needs is read out of op here, once, and the
	// row loop then touches nothing shared until a batch fills (#2649).
	tally := op.newBudgetTally()
	var sub Operator
	var rb morselRebinder
	defer func() {
		if sub != nil {
			_ = sub.Close()
		}
	}()
	for {
		morsel, ok, err := next(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sub, rb, err = op.subFor(sub, rb, morsel); err != nil {
			return nil, err
		}
		out, err = op.runMorsel(ctx, sub, morsel, &tally, &morselCharge{}, out, &slab)
		if err != nil {
			if errors.Is(err, errBudgetReached) {
				// Fleet-wide result budget exceeded: keep the rows produced so far
				// and stop dequeuing further work. Next emits them and then
				// ErrScanBudget.
				op.cut.Store(true)
				return out, nil
			}
			return nil, err
		}
	}
	// The work channel drained without the budget tripping, so this worker's last
	// batch is still unpublished. Flush it — one Add per active dimension for the
	// whole worker — so every produced row is charged exactly once and a worker
	// that finishes early still tightens the total the others reconcile against.
	// The verdict is irrelevant here: there is no more work to stop.
	op.flushBudget(&tally)
	return out, nil
}

// subFor returns a sub-plan pointed at morsel: sub re-pointed when rb is non-nil,
// otherwise a fresh one from the factory, closing sub first. It also returns the
// new sub-plan's rebinder (nil when it has none).
func (op *ParallelScanProject) subFor(sub Operator, rb morselRebinder, morsel []graph.NodeID) (Operator, morselRebinder, error) {
	return op.subWith(op.factory, sub, rb, morsel)
}

// subWith is subFor with the sub-plans of factory.
func (op *ParallelScanProject) subWith(factory SubplanFactory, sub Operator, rb morselRebinder, morsel []graph.NodeID) (Operator, morselRebinder, error) {
	if rb != nil {
		rb.RebindMorsel(morsel)
		return sub, rb, nil
	}
	if sub != nil {
		_ = sub.Close()
	}
	built, err := factory(morsel)
	if err != nil {
		return nil, nil, fmt.Errorf("exec: ParallelScanProject subplan build: %w", err)
	}
	rb, _ = built.(morselRebinder)
	return built, rb, nil
}

// rowBatch is a run of result rows of one width w packed flat: row i is
// vals[i*w : (i+1)*w]. A zero-width batch holds n empty rows and no values.
type rowBatch struct {
	vals []expr.Value
	w    int
	n    int
}

// row returns row i of b, capacity-clipped so an append by a consumer can never
// write into the next row.
func (b *rowBatch) row(i int) Row {
	if b.w == 0 {
		return Row{}
	}
	lo := i * b.w
	return b.vals[lo : lo+b.w : lo+b.w]
}

// chargeMorsel charges one morsel's node references to storageReads, once the
// sub-plan's Init has read them.
func (op *ParallelScanProject) chargeMorsel(morsel []graph.NodeID) {
	// The morsel's node references have now been read: the fused sub-plan's scan
	// leaf collects every id it will emit inside its own Init (AllNodesScan.Init),
	// in one pass over the morsel walker, so the count is known here in O(1) and
	// the row loop needs no per-record increment. One atomic add per MORSEL — with
	// [DefaultMorselSize] at 1024, one per 1024 node references — is what keeps it
	// off the row path. That granularity is not a preference: this very operator
	// measured a pair of per-row shared atomics at 18.9% of flat CPU and a hard
	// stop in scaling past four workers (rmp #2649, see [budgetTally]).
	//
	// Charging right after Init rather than after the drain is also what makes the
	// figure exact when the drain exits early on the result budget: the records
	// were read either way, and a figure that omitted them would under-report the
	// storage cost of a capped query.
	op.storageReads.Add(int64(len(morsel)))
}

// runMorsel initialises sub over morsel, drains it, and appends the deep-copied
// result rows to out as packed batches, returning the extended list. The caller
// owns sub's lifecycle and Closes it.
//
// The values are copied into slab, the worker's arena: a morsel
// scan→filter→project yields at most one row per morsel node, so a slab of
// len(morsel)*width holds the whole morsel, and the slab persists across the
// worker's morsels, so a filtered morsel leaves its unused tail to the next. When
// the remaining capacity cannot hold a row a fresh slab — and so a fresh batch —
// is started; earlier batches stay valid because they alias the prior,
// still-referenced slab. The slab is owned solely by this worker until wg.Wait,
// so it needs no synchronisation. The element Values are escaping-safe
// (fully-materialised, never a reused lazy node), so copying them into the slab
// and sharing them is sufficient and correct.
func (op *ParallelScanProject) runMorsel(ctx context.Context, sub Operator, morsel []graph.NodeID, tally *budgetTally, charge *morselCharge, out []rowBatch, slab *[]expr.Value) ([]rowBatch, error) {
	if err := sub.Init(ctx); err != nil {
		return out, err
	}
	op.chargeMorsel(morsel)
	cur := -1 // index in out of the batch being filled by this morsel
	var row Row
	for {
		ok, err := sub.Next(&row)
		if err != nil {
			return out, err
		}
		if !ok {
			break
		}
		w := len(row)
		if w > 0 && cap(*slab)-len(*slab) < w {
			n := len(morsel) * w
			if n < w {
				n = w
			}
			*slab = make([]expr.Value, 0, n)
			cur = -1
		}
		if cur < 0 || out[cur].w != w {
			out = append(out, rowBatch{vals: (*slab)[len(*slab):len(*slab)], w: w})
			cur = len(out) - 1
		}
		*slab = append(*slab, row...)
		b := &out[cur]
		b.vals = b.vals[:len(b.vals)+w]
		b.n++
		// Charge the row into this worker's private tally; only when the batch
		// fills does the shared total get touched at all.
		if tally.chargeBudget(row) && op.flushBudget(tally) {
			return out, errBudgetReached
		}
		if err := charge.row(ctx, row); err != nil {
			return out, err
		}
	}
	return out, nil
}

// runSerialPlan switches the leaf to its source's serial plan when the source
// offers one ([serialPlanner]), reporting whether it did. count records the
// engagement metrics, which the post-walk caller has already recorded. A build or
// Init error is the leaf's Init error.
func (op *ParallelScanProject) runSerialPlan(ctx context.Context, count bool) (bool, error) {
	plan, ok, err := startSerialPlan(ctx, op.g)
	if !ok {
		return false, nil
	}
	op.serial = plan
	if count {
		metrics.IncCounter(metricParallelScanProjectEngage, 1)
		metrics.IncCounter(metricParallelScanProjectSerial, 1)
	}
	if err != nil {
		op.initErr = err
	}
	return true, err
}

// nextInline is Next on the budget==1 inline path: it drives the one sub-plan
// over the morsels in order on the calling goroutine and returns its rows
// directly. The row is the sub-plan's own buffer, valid until the next call —
// the Volcano contract every serial operator gives. The result budget charges
// the same private tally the one worker would, and the row that trips it is the
// last one before [ErrScanBudget].
func (op *ParallelScanProject) nextInline(out *Row) (bool, error) {
	if op.stopped {
		return false, ErrScanBudget
	}
	if op.inlineErr != nil {
		return false, op.inlineErr
	}
	for {
		if !op.live {
			if op.mi >= len(op.morsels) {
				op.flushBudget(&op.tally)
				return false, nil
			}
			if err := op.ctx.Err(); err != nil {
				return false, err
			}
			morsel := op.morsels[op.mi]
			// Init built the sub-plan over the first morsel already.
			if op.mi > 0 {
				var err error
				if op.sub, op.rb, err = op.subFor(op.sub, op.rb, morsel); err != nil {
					op.inlineErr = err
					return false, err
				}
			}
			op.mi++
			if err := op.sub.Init(op.ctx); err != nil {
				return false, err
			}
			op.chargeMorsel(morsel)
			op.live = true
		}
		ok, err := op.sub.Next(out)
		if err != nil {
			return false, err
		}
		if !ok {
			op.live = false
			continue
		}
		if op.tally.chargeBudget(*out) && op.flushBudget(&op.tally) {
			op.stopped = true
		}
		return true, nil
	}
}

// Next streams the per-worker result rows. The first call joins every worker
// synchronously (wg.Wait) on the calling goroutine, surfaces the first worker
// error if any, then gathers the per-worker batch lists in worker order without
// copying a row. Subsequent calls advance the (batch, row) cursor.
func (op *ParallelScanProject) Next(out *Row) (bool, error) {
	// The serial plan forwards first and alone (rmp #3194): it is the serial
	// pipeline, which checks no context per row of its own, and on a budget of one
	// worker this call runs once per result row.
	if op.serial != nil && op.initErr == nil {
		return op.serial.Next(out)
	}
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.initErr != nil {
		return false, op.initErr
	}
	if op.inline {
		return op.nextInline(out)
	}
	if op.alone {
		return op.nextAlone(out)
	}
	if op.win.active {
		return op.nextWindowed(out)
	}

	if !op.joined {
		op.wg.Wait() // happens-before: every worker has returned and written its buffer
		op.trap.rethrow()
		op.joined = true
		select {
		case err := <-op.workErr:
			return false, err
		default:
		}
		// Stream the per-worker batch lists in worker index order. The order is
		// irrelevant to correctness (a full scan is unordered), but a fixed order
		// keeps the stream deterministic for a given partition. Only the batch
		// headers are gathered; no row is copied.
		n := 0
		for _, r := range op.results {
			n += len(r)
		}
		op.batches = make([]rowBatch, 0, n)
		for _, r := range op.results {
			op.batches = append(op.batches, r...)
		}
	}

	for op.bi < len(op.batches) && op.pos >= op.batches[op.bi].n {
		op.bi++
		op.pos = 0
	}
	if op.bi >= len(op.batches) {
		if op.cut.Load() {
			return false, ErrScanBudget
		}
		return false, nil
	}
	*out = op.batches[op.bi].row(op.pos)
	op.pos++
	return true, nil
}

// leafColumnsDeclarer is implemented by a [ParallelScanProject]'s node source
// when the planner knows the leaf's output columns (rmp #3194). Like
// [serialPlanner] it is unexported with an exported method, so the planner's
// source type can satisfy it.
type leafColumnsDeclarer interface {
	LeafColumnsAre(cols []string) bool
}

// columnsAre reports whether the leaf emits exactly cols, in order, as its node
// source declares; a source that declares nothing makes it false. It satisfies
// [columnDeclarer], so [EmitsExactly] can elide a final column passthrough over
// the leaf exactly as it does over the serial projection the leaf replaces.
func (op *ParallelScanProject) columnsAre(cols []string) bool {
	d, ok := op.g.(leafColumnsDeclarer)
	return ok && d.LeafColumnsAre(cols)
}

// serialDelegate returns the serial plan the leaf runs at a budget of one worker,
// or nil when it runs its morsel path or its Init failed. It satisfies
// [serialDelegator].
func (op *ParallelScanProject) serialDelegate() Operator {
	if op.initErr != nil {
		return nil
	}
	return op.serial
}

// rowCountHint reports the EXACT number of rows the leaf will emit, so the
// materialise drain can presize its backing slice once (#1720) instead of
// re-growing it across the whole result — a regrowth the serial pipeline never
// pays, because its scan leaf already forwards a hint through its Project (rmp
// #2209). Every row is produced before the first Next, so the count is known once
// the workers have finished: the call joins them (wg.Wait) and sums the batch
// lengths. It neither surfaces a worker error nor marks the leaf joined; Next
// still does both. On an Init error it reports no hint. It satisfies
// [rowCountHinter].
func (op *ParallelScanProject) rowCountHint() (int, bool) {
	if op.initErr != nil {
		return 0, false
	}
	if op.serial != nil {
		if h, ok := op.serial.(rowCountHinter); ok {
			return h.rowCountHint()
		}
		return 0, false
	}
	if op.inline {
		// Nothing is produced before the drain, so only a bound is available, and
		// it is reported only when the sub-plan emits one row per scanned node —
		// the case in which the serial pipeline's scan forwards a hint as well. A
		// filtered sub-plan reports none, as a serial Filter does.
		if b, ok := op.sub.(oneRowPerNoder); ok && b.EmitsOneRowPerNode() {
			return op.hint, true
		}
		return 0, false
	}
	if op.win.active {
		// Rows are produced as the consumer pulls them: no count is known.
		return 0, false
	}
	op.wg.Wait() // happens-before: every worker has returned and written its buffer
	n := 0
	for _, w := range op.results {
		for _, b := range w {
			n += b.n
		}
	}
	return n, true
}

// storageAccesses reports the node references this leaf's workers consumed. It
// implements the storageAccessCounter marker in profile.go, so PROFILE renders
// this operator's cell as MEASURED rather than as the UNKNOWN "?" it printed
// between rmp #2760 and #2762 — and the bare 0 it printed before #2760, which is
// the figure docs/explain-profile-honesty-audit-2026-09-03.md §3 refutation 3
// reproduced: 2000 nodes walked, `dbhits=0` reported, in a column where 0 also
// means "read no storage".
//
// # Why the emitted row count could never have been this number
//
// The fused sub-plan carries the WHERE as a Selection, so this leaf emits the
// admitted rows and reads every scanned one — which is exactly the min-label shape
// the parallel scan exists for. [StorageRecordScan]'s derivation would therefore
// have replaced an obvious zero with a plausible wrong number, which is why the
// leaf never carried that marker and why the figure had to be counted.
//
// # What it counts, exactly
//
// One access per node reference the operator's access path yielded and a worker
// consumed. Init walks the row source once, on the calling goroutine — the whole
// graph, one label's bitmap, or a multi-label intersection, whichever the planner
// chose — and splits that walk into disjoint morsels covering it exactly;
// [ParallelScanProject.runMorsel] charges each morsel's length once, after the
// sub-plan's scan leaf has read it. So a completed scan reports the same figure
// the sub-threshold serial plan reports for the same query on the same graph,
// which is the parity rmp #2762 restored.
//
// A node reference is counted ONCE even though two phases touch it — Init's walk
// of the access path, and the morsel scan's re-read of the slice Init already owns.
// Charging both would put the parallel plan at 2N against the serial plan's N for
// identical work, which is a threshold-dependent figure of exactly the kind this
// task removed.
//
// Init does NOT reset the counter, which is [storageAccessCounter]'s documented
// contract: the figure covers the operator's whole lifetime, including any Init it
// has been restarted by.
func (op *ParallelScanProject) storageAccesses() int64 { return op.storageReads.Load() }

// Close cancels any still-running workers and joins them. It is idempotent and
// safe whether or not Next was ever called: wg.Wait returns immediately once the
// workers have drained, and cancel unblocks a worker stalled on ctx or inside a
// sub-plan's Next.
func (op *ParallelScanProject) Close() error {
	if op.cancel != nil {
		op.cancel()
	}
	op.wg.Wait()
	op.mem.close()
	// Every worker has returned, so nothing reads the input any more.
	op.gov.putIDBuf(op.idBuf)
	op.idBuf = nil
	op.morsels = nil
	if op.sub != nil {
		_ = op.sub.Close()
		op.sub, op.rb, op.live = nil, nil, false
	}
	if op.serial != nil {
		_ = op.serial.Close()
		op.serial = nil
	}
	if op.entered {
		op.gov.Leave()
		op.entered = false
	}
	return nil
}
