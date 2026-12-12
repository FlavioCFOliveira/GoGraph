package exec

// parallel_aggregate.go — ParallelCountScan operator (#1672).
//
// ParallelCountScan is a morsel-parallel leaf operator specialised for the
// single shape that a parallel reduce can serve while staying BIT-IDENTICAL to
// the serial AllNodesScan + EagerAggregation pipeline: a group-by-less
// count(*) / count(<scan-var>) over a bare full-node scan.
//
// # Why count only
//
// The reduce combines per-worker partials with int64 addition. For count this
// is exact under any partition: int64 addition is associative and commutative
// (even on two's-complement wraparound), and count's NULL-skip is a per-value
// predicate independent of partition order, so the combined total equals the
// serial single-counter result regardless of how the node range is split. The
// other aggregates do not share this property and are deliberately NOT served
// here:
//
//   - sum over floats and avg are non-associative under IEEE-754 addition, so a
//     partitioned summation can differ from the serial left-fold in the last
//     ULP(s);
//   - integer sum carries an order-sensitive overflow guard whose firing depends
//     on the intermediate prefix, hence on the partition boundaries;
//   - collect / percentile / stdev are buffering or order-dependent.
//
// The planner routes every non-count shape to the serial path. The
// [github.com/FlavioCFOliveira/GoGraph/cypher/funcs].Aggregator interface
// exposes only Init/Step/Result (no Combine), which structurally prevents a
// future float aggregate from reaching this int64 combine by accident.
//
// # Architecture
//
// Init collects every live NodeID once, on the calling goroutine (identical to
// AllNodesScan.Init / ParallelScan.Init), splits the owned slice into disjoint
// morsels of [DefaultMorselSize] IDs, and launches up to GOMAXPROCS worker
// goroutines. Each worker owns a PRIVATE int64 counter and counts the IDs in
// the morsels it dequeues, and never touches the graph after the single-threaded
// collection. There is no per-row output channel — that funnel is exactly the
// scaling ceiling this operator removes.
//
// Since rmp #2762 a worker touches exactly one shared word — op.storageReads,
// the db-hits figure this leaf reports — and touches it once per MORSEL rather
// than once per node. [ParallelCountScan.countWorker] states why that
// granularity is required rather than merely preferred.
//
// The first call to Next joins every worker synchronously via wg.Wait on the
// caller's goroutine, then sums the per-worker partials into the single result
// row. The happens-before edge (worker return → wg.Done → wg.Wait) makes the
// combine race-free with no additional synchronisation. Because the join and
// combine run on the goroutine that drives Next, no worker goroutine outlives
// the statement: wg.Wait joins every one of them before Next returns. (This
// used to credit the graph's visibility-barrier RLock, lpg.Graph.View; rmp
// #2344 removed it and a read takes no barrier.)
//
// # Bounded resources
//
// At most GOMAXPROCS workers. The work channel is buffered to the morsel count
// and pre-filled, so no goroutine blocks sending work. No goroutine leak: every
// worker exits when the work channel drains or ctx is cancelled, and Close
// cancels then joins any worker that a never-called Next left running.
//
// # Cancellation
//
// Workers check ctx.Err between morsels; Next checks ctx.Err before joining.
//
// # Concurrency contract
//
// ParallelCountScan is NOT safe for concurrent use (the caller drives
// Init/Next/Close from a single goroutine).

import (
	"context"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ParallelCountScan is a Volcano leaf operator that computes a group-by-less
// count over a full node scan using per-worker partial counters combined once
// at the end. It emits exactly one row with a single [expr.IntegerValue]
// column carrying the total live-node count.
//
// At a governor budget of one worker, when its node source offers the serial plan
// it replaces ([serialPlanner]), it runs that plan and spawns no worker; if the
// budget was known before the walk it collects nothing (rmp #2125).
//
// ParallelCountScan is NOT safe for concurrent use.
type ParallelCountScan struct {
	g       nodeWalker
	ctx     context.Context    //nolint:containedctx // stored for per-Next ctx check
	initErr error              // error captured during Init (e.g. cancellation)
	gov     *ParallelGovernor  // adaptive worker-budget governor (nil = unbounded)
	cancel  context.CancelFunc // cancels the worker context

	partials []int64 // one private counter per worker; read only after wg.Wait
	errs     []error // one private error per range worker; read only after wg.Wait

	// storageReads accumulates the node references the workers consumed, for
	// [ParallelCountScan.storageAccesses] (rmp #2762). It is the ONE piece of
	// shared mutable state a worker touches, and it is touched once per MORSEL —
	// see [ParallelCountScan.countWorker] for why that is not the per-row atomic
	// the sibling leaf's #2649 audit removed.
	storageReads atomic.Int64

	wg         sync.WaitGroup
	morselSize int
	total      int64

	entered bool // true once Init registered with the governor, so Close calls gov.Leave exactly once
	// idBuf holds the collected input that the morsels slice, taken from the
	// governor's pool; Close returns it once the workers have finished (rmp #3193).
	idBuf  *idBuf
	joined bool // true once the workers have been joined and the total combined
	done   bool // true after the single result row has been emitted

	// serial is the source's serial plan, run instead of the workers when the
	// budget is one worker and the source offers one ([serialPlanner]).
	serial Operator
}

// NewParallelCountScan creates a ParallelCountScan over g. morselSize controls
// the chunk size per worker; pass 0 to use [DefaultMorselSize]. gov is the
// engine-shared adaptive worker-budget governor (nil = unbounded GOMAXPROCS).
func NewParallelCountScan(g nodeWalker, morselSize int, gov *ParallelGovernor) *ParallelCountScan {
	if morselSize <= 0 {
		morselSize = DefaultMorselSize
	}
	return &ParallelCountScan{g: g, morselSize: morselSize, gov: gov}
}

// Init collects all node IDs, partitions them into morsels, and launches worker
// goroutines that each accumulate a private count. The combine is deferred to
// the first Next call so every worker is joined on the Next goroutine, inside
// the engine's visibility barrier.
func (op *ParallelCountScan) Init(ctx context.Context) error {
	op.ctx = ctx
	// A re-Init drops the previous buffer rather than pooling it: workers of
	// the previous run may not have been joined yet.
	op.idBuf = nil
	op.joined = false
	op.done = false
	op.total = 0
	op.errs = nil
	if op.serial != nil {
		_ = op.serial.Close()
		op.serial = nil
	}
	op.cancel = func() {}

	// Register with the governor BEFORE collecting the input (rmp #2125), so a
	// concurrent leaf computing its budget during this walk already counts this
	// one. Guarded by op.entered so a re-Init does not register twice; Close
	// deregisters.
	if !op.entered {
		op.gov.register()
		op.entered = true
	}

	// A budget of one worker, known before the walk, runs the source's serial
	// plan and collects nothing (rmp #2125); see [serialPlanner].
	if op.gov.budget(0) == 1 {
		if done, err := op.runSerialPlan(ctx, true); done {
			return err
		}
	}

	// A source scanned by id ranges collects nothing: each worker counts the
	// ranges it takes (task 3451).
	rm, rerr := rangeMorselsOf(ctx, op.g, op.morselSize)
	if rerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelCountScan init: %w", rerr)
		return op.initErr
	}
	if rm != nil {
		return op.startRanged(ctx, rm)
	}

	// Collect all NodeIDs on the calling goroutine (same pattern as
	// AllNodesScan.Init). This is the ONLY phase that touches graph state.
	buf, abandoned, cerr := collectNodeIDs(ctx, op.g, op.gov, false)
	if cerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelCountScan init cancelled: %w", cerr)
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
		// Nothing to scan: the single row carries a count of zero. No workers.
		return nil
	}

	morsels := splitMorsels(nodeIDs, op.morselSize)

	// Adaptive worker budget shared across concurrent queries (#1705): divide
	// the GOMAXPROCS pool by the number of parallel leaves in flight so N
	// concurrent scans don't each spawn GOMAXPROCS workers. The leaf registered at
	// the top of Init; the budget reads the in-flight count as it stands now.
	nWorkers := op.gov.budget(len(morsels))
	metrics.IncCounter(metricParallelCountEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelCountSerial, 1)
		// Concurrent leaves registered during the walk: the serial plan still
		// beats a lone worker, the walk notwithstanding.
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
	}

	// Bounded work channel pre-filled with every morsel (cap == morsel count),
	// so no send blocks and the channel is closed before any worker starts.
	workCh := make(chan []graph.NodeID, len(morsels))
	for _, m := range morsels {
		workCh <- m
	}
	close(workCh)

	wCtx, cancel := context.WithCancel(ctx)
	op.cancel = cancel
	op.partials = make([]int64, nWorkers)
	op.wg.Add(nWorkers)

	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			pprof.Do(wCtx, pprof.Labels("component", "cypher-parallel-count-scan", "worker", fmt.Sprintf("%d", i)), func(ctx context.Context) {
				op.partials[i] = op.countWorker(ctx, workCh)
			})
		}()
	}
	return nil
}

// startRanged counts a source scanned by id ranges (task 3451): the governor
// budget is sized by the range count; at a budget of one the serial plan runs
// when the source offers one, and otherwise every worker — one at least —
// counts the ranges it takes, each with its own cursor, collecting no id.
func (op *ParallelCountScan) startRanged(ctx context.Context, rm *nodeRangeMorsels) error {
	if rm.n == 0 {
		return nil // nothing to scan: the single row carries a count of zero
	}
	nWorkers := op.gov.budget(rm.count())
	metrics.IncCounter(metricParallelCountEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelCountSerial, 1)
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
	}
	wCtx, cancel := context.WithCancel(ctx)
	op.cancel = cancel
	op.partials = make([]int64, nWorkers)
	op.errs = make([]error, nWorkers)
	op.wg.Add(nWorkers)
	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			pprof.Do(wCtx, pprof.Labels("component", "cypher-parallel-count-scan", "worker", fmt.Sprintf("%d", i), "mode", "ranges"), func(ctx context.Context) {
				op.partials[i], op.errs[i] = op.countRanges(ctx, rm)
			})
		}()
	}
	return nil
}

// countRanges counts the nodes of the ranges this worker takes. Like
// [ParallelCountScan.countWorker] it touches op.storageReads once per range,
// never once per node.
func (op *ParallelCountScan) countRanges(ctx context.Context, rm *nodeRangeMorsels) (int64, error) {
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		i := rm.next.Add(1) - 1
		if i >= rm.n {
			return n, nil
		}
		from, to := rm.bounds(i)
		read, err := rm.r.countRange(ctx, from, to)
		n += read
		if read > 0 {
			op.storageReads.Add(read)
		}
		if err != nil {
			return n, err
		}
	}
}

// countWorker dequeues morsels and returns the count of NodeIDs processed until
// the work channel drains or ctx is cancelled. It owns its private return value
// and the immutable morsel sub-slices it reads, and touches no graph state.
//
// It touches exactly one piece of shared mutable state — op.storageReads — and
// touches it once per MORSEL, never once per node. That granularity is the whole
// of rmp #2762's concurrency discipline, and it is a correctness requirement of
// CLAUDE.md's mandate 3 rather than a tuning preference: a per-node atomic on a
// morsel-parallel scan is a contention defect. The sibling leaf measured exactly
// that shape — two process-shared atomics bumped per produced row — at 18.9% of
// flat CPU, and it stopped the operator scaling past four workers (rmp #2649,
// see [budgetTally]). With [DefaultMorselSize] at 1024 this is one atomic add per
// 1024 node references, on a counter no worker ever reads back, so no worker ever
// waits on another.
func (op *ParallelCountScan) countWorker(ctx context.Context, workCh <-chan []graph.NodeID) int64 {
	var n int64
	for morsel := range workCh {
		if ctx.Err() != nil {
			return n
		}
		// Every NodeID in a bare full-node scan binds a non-null node, so both
		// count(*) and count(<scan-var>) increment once per ID — the per-morsel
		// length is the exact contribution.
		//
		// The same length is this morsel's storage-access contribution, and for the
		// same reason: the operator's access path yielded exactly these node
		// references and this worker consumed every one of them. It is accumulated
		// in the worker-local `read` and published in one atomic add below.
		read := int64(len(morsel))
		n += read
		op.storageReads.Add(read)
	}
	return n
}

// storageAccesses reports the node references this leaf's workers consumed. It
// implements the storageAccessCounter marker in profile.go, so PROFILE renders
// this operator's cell as MEASURED rather than as the UNKNOWN "?" it printed
// between rmp #2760 and #2762 — and the bare 0 it printed before #2760.
//
// # Why the emitted row count could never have been this number
//
// A count leaf emits exactly ONE row however many nodes it walked, so
// [StorageRecordScan]'s derivation — one record read per row emitted — is wrong
// here by the whole graph. That is why the leaf never carried that marker, and
// why this figure had to be counted rather than inferred.
//
// # What it counts, exactly
//
// One access per node reference the operator's access path yielded and a worker
// consumed. Init walks the node source once, on the calling goroutine, and splits
// that walk into disjoint morsels covering it exactly; a worker then consumes
// whole morsels. So a completed scan reports the same figure a serial full-node
// scan of the same graph reports — the parity rmp #2762 restored — and a scan cut
// short by cancellation reports the morsels that were dequeued rather than the
// ones that were not.
//
// A node reference is counted ONCE even though two phases touch it: Init's walk
// of the access path, and the worker's consumption of the morsel slice Init
// already owns. Charging both would put the parallel plan at 2N against the
// serial plan's N for identical work, which is a threshold-dependent figure of
// exactly the kind this task removed.
//
// Init does NOT reset the counter, which is [storageAccessCounter]'s documented
// contract: the figure covers the operator's whole lifetime, including any Init
// it has been restarted by.
func (op *ParallelCountScan) storageAccesses() int64 { return op.storageReads.Load() }

// runSerialPlan switches the leaf to its source's serial plan when the source
// offers one ([serialPlanner]), reporting whether it did. count records the
// engagement metrics, which the post-walk caller has already recorded. A build or
// Init error is the leaf's Init error.
func (op *ParallelCountScan) runSerialPlan(ctx context.Context, count bool) (bool, error) {
	plan, ok, err := startSerialPlan(ctx, op.g)
	if !ok {
		return false, nil
	}
	op.serial = plan
	if count {
		metrics.IncCounter(metricParallelCountEngage, 1)
		metrics.IncCounter(metricParallelCountSerial, 1)
	}
	if err != nil {
		op.initErr = err
	}
	return true, err
}

// Next emits the single aggregated row on its first call. It joins every worker
// synchronously (wg.Wait) on the calling goroutine, then sums the per-worker
// partials. Subsequent calls report end-of-stream.
func (op *ParallelCountScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.initErr != nil {
		return false, op.initErr
	}
	if op.serial != nil {
		return op.serial.Next(out)
	}
	if op.done {
		return false, nil
	}

	if !op.joined {
		op.wg.Wait() // happens-before: every worker has returned and written its partial
		op.joined = true
		for _, err := range op.errs {
			if err != nil {
				op.initErr = err
				return false, err
			}
		}
		var total int64
		for _, p := range op.partials {
			total += p // int64 addition: associative, partition-invariant for count
		}
		op.total = total
	}

	op.done = true
	*out = Row{expr.IntegerValue(op.total)}
	return true, nil
}

// Close cancels any still-running workers and joins them. It is idempotent and
// safe whether or not Next was ever called: wg.Wait returns immediately once the
// workers have drained, and cancel unblocks a worker stalled on ctx.
func (op *ParallelCountScan) Close() error {
	if op.cancel != nil {
		op.cancel()
	}
	op.wg.Wait()
	// Every worker has returned, so nothing reads the input any more.
	op.gov.putIDBuf(op.idBuf)
	op.idBuf = nil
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
