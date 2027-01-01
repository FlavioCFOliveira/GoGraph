package exec

// parallel_aggregate_scan.go — ParallelAggregateScan operator (#2111).
//
// ParallelAggregateScan is a morsel-parallel leaf that generalises
// [ParallelCountScan] (#1672) to the full family of aggregates that admit a
// deterministic, BYTE-IDENTICAL-to-serial parallel combine: count(*) / count(v),
// min, and max — global (group-by-less) and their GROUP BY forms. Every other
// aggregate (float sum/avg, int sum, collect, percentile, stdev) has no
// byte-identical combine and is structurally kept on the serial path: the
// planner never routes it here, and this operator carries no reducer kind that
// could accumulate it. The [github.com/FlavioCFOliveira/GoGraph/cypher/funcs].Aggregator
// interface remains free of any Combine method — the parallel merge lives here,
// as a closed, plan-selected kernel, exactly as the design mandates.
//
// # Why min/max are byte-identical to serial (position-carrying combine)
//
// Serial [funcs.MinAgg]/[funcs.MaxAgg] keep the CANONICAL representative among
// [expr.Compare]-ties (rmp #2124; see minmax_canonical.go), and that retained value
// is a COMPARED value: Compare(int 1, float 1.0) == 0 yet they stringify
// differently ("1" vs "1.0"); -0.0 and +0.0 tie yet stringify differently; distinct
// NaN payloads tie. A combine that ignored the representation would therefore be a
// FALSE GREEN — it agrees with serial only until the data places such a tie at the
// extremum.
//
// Each per-worker partial for a min/max reducer carries (extremum value, global
// scan index of that value). Morsels are CONTIGUOUS slices of the deterministically
// collected node-ID list (the [nodeWalker].WalkNodeIDs order, stable at the
// query's pinned snapshot), and each morsel carries its base offset, so the
// global scan index of a row is base+localOffset — exactly the serial scan order.
// The per-worker update, and the cross-worker combine, both break a Compare-tie
// first by the canonical representation and then, between identical
// representations, by the LOWEST global scan index. The result is the canonical
// Compare-extremal value: precisely the representative serial keeps. It is a pure
// function of the set {(value, index)}, independent of worker count, morsel size,
// and scheduling — byte-identical to serial for ALL tie cases.
//
// # Group-by determinism
//
// Each worker builds a private group→partial map keyed by the EXACT serial
// grouping identity ([expr.HashRowEquivalent] + [rowsEqual], the same functions
// [EagerAggregation] uses), so an int/float bucket collision resolves into the
// same groups the serial path forms. The merge combines same-identity groups by
// the same comparator; the per-key combine is the associative count add / the
// position-carrying min/max semilattice above, so the (key, aggregated-value)
// multiset is partition-invariant. Each worker also tracks, per group, the
// minimum global scan index at which the group was seen (its first-seen position);
// the merged groups are emitted in ascending first-seen order, which reproduces
// the serial insertion order (group-creation order in scan order) byte-for-byte —
// so even a downstream positional read or a bare LIMIT observes the serial order.
//
// # Bounded resources
//
// Worker count is [ParallelGovernor.Enter]'s budget (≈ GOMAXPROCS / leaves in
// flight), so N concurrent parallel queries do not oversubscribe the cores. The
// work channel is pre-filled to the morsel count and closed before any worker
// starts, so no send blocks. For group-by, each worker's group count is capped at
// maxGroups and its retained group-key bytes at maxBytes (fail-fast with
// [ErrAggMemoryExceeded]); the merged map is capped identically. Because a worker's
// partials are a subset of the whole, neither per-worker cap can trip for an input
// the serial path accepts, so the caps bound peak memory without changing the
// result for any accepted input.
//
// # Inline-serial short-circuit (budget == 1)
//
// When the leaf's node source offers the serial plan it replaces
// ([serialPlanner]), a budget of one worker runs that plan instead of anything
// below, and, if the budget was known before the walk, collects nothing (rmp
// #2209, #2125). The short-circuit below serves sources without one.
//
// The worker count is [ParallelGovernor.Enter]'s budget, and under high
// concurrency the governor throttles every in-flight query toward budget 1. At
// budget 1 the multi-worker machinery — a goroutine, a work channel, a cancellable
// context, and a pprof.Do frame — would only ever run ONE worker over every
// morsel, so it is pure overhead and, under saturation, a measurable regression.
// When Enter returns 1 the operator therefore runs that single worker SYNCHRONOUSLY
// on the calling goroutine (no goroutine, no channel, no context.WithCancel, no
// pprof.Do): a lone worker dequeues every morsel, so iterating the morsel slice in
// order is identical to draining the pre-filled work channel, and the accumulated
// state — hence the result rows and the position-carrying tie representative — is
// byte-identical to the multi-worker path evaluated at one worker. combine() still
// folds the single state on the Next goroutine, and an inline error surfaces
// through Next exactly like a worker error, so nothing downstream can tell the two
// paths apart.
//
// # Lifecycle / cancellation / concurrency contract
//
// The join (wg.Wait) and the single-goroutine combine run on the goroutine that
// drives Next; no worker goroutine outlives the statement, because wg.Wait joins
// every one of them before Next returns. (This used to credit the graph's
// visibility-barrier RLock, lpg.Graph.View; rmp #2344 removed it and a read takes
// no barrier, so the join is what bounds the workers.) The
// happens-before edge (worker return → wg.Done → wg.Wait) makes the read of each
// worker's state race-free with no extra synchronisation. Workers check ctx.Err
// between morsels and periodically inside the drain loop; Close cancels then joins
// any worker a never-called Next left running, so there is no goroutine leak.
//
// ParallelAggregateScan is NOT safe for concurrent use (the caller drives
// Init/Next/Close from a single goroutine).

import (
	"context"
	"fmt"
	"runtime/pprof"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// AggReducerKind identifies the deterministic, byte-identical-to-serial combine a
// [ParallelAggregateScan] reducer applies to one aggregate column. Only these four
// kinds have an admitted parallel combine; the planner emits no other kind.
type AggReducerKind uint8

const (
	// ReduceCountStar counts every row (count(*)). The combine is int64 addition.
	ReduceCountStar AggReducerKind = iota
	// ReduceCount counts non-NULL argument values (count(v)). The combine is int64
	// addition; the NULL-skip is a per-value predicate independent of partition.
	ReduceCount
	// ReduceMin keeps the minimum argument value under [expr.Compare], ties broken
	// by lowest global scan index (position-carrying). NULLs are skipped.
	ReduceMin
	// ReduceMax keeps the maximum argument value under [expr.Compare], ties broken
	// by lowest global scan index (position-carrying). NULLs are skipped.
	ReduceMax
)

// AggInputFactory builds an independent sub-plan that emits the PRE-AGGREGATION
// rows for exactly the node IDs in ids: one row per node in scan order, laid out
// as [groupKey0..groupKey{nKeys-1}, aggArg0..aggArg{nAggs-1}] — the same layout
// [EagerAggregation]'s pre-projection installs, evaluated by the same closures, so
// each worker's per-node key/argument values are byte-identical to serial. Each
// call must return a fresh operator sharing NO mutable state with any other call's
// (the planner rebuilds the pre-projection over a per-worker walker and a
// per-worker buildOpts copy). The ids slice is owned by the caller and is
// read-only for the operator's lifetime. The returned operator is driven
// Init → Next* → Close by exactly one worker goroutine — or, when it implements
// [morselRebinder], built once per worker and re-pointed and re-initialised for
// each further morsel (rmp #2209). When it is also a [ChunkProducer] the worker
// consumes it column-major through FillChunk instead of Next (rmp #2208).
type AggInputFactory func(ids []graph.NodeID) (Operator, error)

// reducerAcc is one reducer's partial accumulation for one group (or the single
// global group). count is used by the count reducers; val/pos carry the
// position-tagged extremum for the min/max reducers (val == nil ⇒ no non-NULL
// value seen yet).
//
// A min/max accumulator fed from an integer chunk column holds its best UNBOXED in
// ival while ihas is set, and val stays nil; [reducerAcc.seal] boxes it into val
// once, before the combine. A boxed candidate seals first, so val and ihas are
// never both live (rmp #2208).
type reducerAcc struct {
	val   expr.Value
	pos   int64
	count int64
	ival  int64
	ihas  bool
}

// stepInt folds the integer candidate x at global scan index idx into a min
// (isMax false) or max accumulator. While the best is an unboxed integer it
// compares the primitives — integer order equals [expr.Compare] on two integers —
// with the same lowest-index tie-break [betterMin]/[betterMax] apply; once the
// best is boxed it falls back to [reducerAcc.stepValue].
func (a *reducerAcc) stepInt(x, idx int64, isMax bool) {
	switch {
	case a.ihas:
		if (isMax && x > a.ival) || (!isMax && x < a.ival) || (x == a.ival && idx < a.pos) {
			a.ival, a.pos = x, idx
		}
	case a.val == nil:
		a.ihas, a.ival, a.pos = true, x, idx
	default:
		a.stepValue(expr.IntegerValue(x), idx, isMax)
	}
}

// stepValue folds the non-NULL boxed candidate v at global scan index idx into a
// min (isMax false) or max accumulator under [betterMin]/[betterMax].
func (a *reducerAcc) stepValue(v expr.Value, idx int64, isMax bool) {
	a.seal()
	if a.val == nil {
		a.val, a.pos = v, idx
		return
	}
	if isMax {
		if betterMax(v, idx, a.val, a.pos) {
			a.val, a.pos = v, idx
		}
		return
	}
	if betterMin(v, idx, a.val, a.pos) {
		a.val, a.pos = v, idx
	}
}

// seal boxes an unboxed integer best into val, leaving the accumulator in the
// form [combineAcc] and [resultValue] read.
func (a *reducerAcc) seal() {
	if a.ihas {
		a.val = expr.IntegerValue(a.ival)
		a.ihas = false
	}
}

// aggGroup is one group's partial state: the boxed grouping key (for collision
// resolution and output), one accumulator per reducer, and the minimum global scan
// index at which any row of the group was seen (first-seen position, used to
// reproduce the serial group-creation order at emit).
type aggGroup struct {
	keyVals  []expr.Value
	accs     []reducerAcc
	firstPos int64
}

// workerState is one worker's private partial: either the global accumulators
// (nKeys == 0) or the group→partial map (nKeys > 0). Read only after wg.Wait.
type workerState struct {
	global []reducerAcc
	table  map[uint64][]*aggGroup
	groups int // distinct group count in table (for the per-worker cap)

	// The worker's morsel sub-plan, owned by this worker alone (rmp #2208/#2209):
	// sub is the operator, rb is non-nil when it can be re-pointed rather than
	// rebuilt, cp is non-nil when it is consumed column-major into chunk, and row
	// is the reusable boxed row of the grouped chunk path.
	sub   Operator
	rb    morselRebinder
	cp    ChunkProducer
	chunk *Chunk
	row   Row
}

// finish closes the worker's sub-plan and seals its global accumulators, leaving
// the state in the form [ParallelAggregateScan.combine] reads.
func (st *workerState) finish() {
	if st.sub != nil {
		_ = st.sub.Close()
		st.sub, st.rb, st.cp, st.chunk, st.row = nil, nil, nil, nil, nil
	}
	for i := range st.global {
		st.global[i].seal()
	}
}

// ParallelAggregateScan is a Volcano leaf operator that partitions a full-node
// scan into contiguous morsels, accumulates per-worker count/min/max partials over
// each morsel's pre-aggregation rows, and combines them into the final aggregation
// result with a deterministic, byte-identical-to-serial combine.
//
// ParallelAggregateScan is NOT safe for concurrent use.
type ParallelAggregateScan struct {
	g           nodeWalker
	ctx         context.Context //nolint:containedctx // stored for per-Next ctx check
	initErr     error
	inlineErr   error // set by the budget==1 inline path; surfaced by Next like a worker error
	factory     AggInputFactory
	gov         *ParallelGovernor
	cancel      context.CancelFunc
	trap        *panicTrap // of the workers of this run; set by Init
	workErr     chan error
	estimateRow func(Row) int64

	reducers []AggReducerKind
	states   []*workerState // one per worker; read only after wg.Wait
	out      []Row          // combined result rows, streamed by Next

	// storageReads accumulates the node references the workers consumed, for
	// [ParallelAggregateScan.storageAccesses] (rmp #2762). It is the ONE piece of
	// shared mutable state a worker touches, folded once per MORSEL in
	// [ParallelAggregateScan.runMorsel] and never once per row.
	storageReads atomic.Int64

	wg         sync.WaitGroup
	nKeys      int
	morselSize int
	maxGroups  int
	maxBytes   int64
	pos        int // cursor into out

	entered bool // Init registered with the governor → Close calls gov.Leave exactly once
	// idBuf holds the collected input that the morsels slice, taken from the
	// governor's pool; Close returns it once the workers have finished (rmp #3193).
	idBuf     *idBuf
	joined    bool // workers joined and result combined
	emptyIn   bool // Init found zero live nodes (no workers spawned)
	globalIn  bool // nKeys == 0 (a single global aggregate)
	ranInline bool // diagnostic seam: Init took the budget==1 inline-serial path

	// serial is the source's serial plan, run instead of any morsel machinery
	// when the budget is one worker and the source offers one ([serialPlanner]).
	serial Operator
}

// NewParallelAggregateScan creates a ParallelAggregateScan over g. nKeys is the
// number of leading grouping-key columns in each pre-aggregation row (0 ⇒ a global
// aggregate); reducers gives the combine for each aggregate column (in order, at
// row columns nKeys+i). factory rebuilds the per-worker pre-aggregation sub-plan.
// morselSize controls the chunk size per worker (0 ⇒ [DefaultMorselSize]); gov is
// the engine-shared worker-budget governor (nil ⇒ unbounded GOMAXPROCS).
func NewParallelAggregateScan(g nodeWalker, factory AggInputFactory, nKeys int, reducers []AggReducerKind, morselSize int, gov *ParallelGovernor) *ParallelAggregateScan {
	if morselSize <= 0 {
		morselSize = DefaultMorselSize
	}
	return &ParallelAggregateScan{
		g:          g,
		factory:    factory,
		nKeys:      nKeys,
		reducers:   reducers,
		morselSize: morselSize,
		gov:        gov,
		maxGroups:  DefaultMaxGroups,
		globalIn:   nKeys == 0,
	}
}

// WithGroupCap sets the maximum distinct group count (per worker and on the merged
// map); 0 keeps [DefaultMaxGroups]. Returns op for chaining; call before Init.
func (op *ParallelAggregateScan) WithGroupCap(maxGroups int) *ParallelAggregateScan {
	if maxGroups > 0 {
		op.maxGroups = maxGroups
	}
	return op
}

// WithByteBudget bounds the estimated retained size of the grouping keys by
// maxBytes (per worker and on the merged map), the group-by analogue of the
// serial [EagerAggregation.WithByteBudget] (#1841). A non-positive maxBytes or a
// nil estimateRow leaves the byte dimension disabled. Returns op for chaining;
// call before Init.
func (op *ParallelAggregateScan) WithByteBudget(maxBytes int64, estimateRow func(Row) int64) *ParallelAggregateScan {
	op.maxBytes = maxBytes
	op.estimateRow = estimateRow
	return op
}

// Init collects all live node IDs on the calling goroutine (the ONLY phase that
// touches graph state), partitions them into contiguous morsels tagged with their
// base offset, and launches the workers. Each worker accumulates private
// count/min/max partials over the morsels it dequeues. The join and combine are
// deferred to the first Next so every worker is joined on the Next goroutine.
func (op *ParallelAggregateScan) Init(ctx context.Context) error {
	op.ctx = ctx
	op.trap = new(panicTrap)
	// A re-Init drops the previous buffer rather than pooling it: workers of
	// the previous run may not have been joined yet.
	op.idBuf = nil
	op.joined = false
	op.emptyIn = false
	op.ranInline = false
	op.inlineErr = nil
	op.pos = 0
	op.out = nil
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
	// plan and collects nothing (rmp #2209, #2125); see [serialPlanner].
	if op.gov.budget(0) == 1 {
		if done, err := op.runSerialPlan(ctx, true); done {
			return err
		}
	}

	// A source scanned by id ranges collects nothing: each worker scans the
	// ranges it takes (task 3451).
	rm, rerr := rangeMorselsOf(ctx, op.g, op.morselSize)
	if rerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelAggregateScan init: %w", rerr)
		return op.initErr
	}
	if rm != nil {
		return op.startRanged(ctx, rm)
	}

	buf, abandoned, cerr := collectNodeIDs(ctx, op.g, op.gov, true)
	if cerr != nil {
		op.initErr = fmt.Errorf("exec: ParallelAggregateScan init cancelled: %w", cerr)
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
		// Nothing to scan: a global aggregate still emits one neutral row; a
		// group-by aggregate emits zero rows. Handled in Next; spawn no workers.
		op.emptyIn = true
		return nil
	}

	morsels := splitMorselsWithBase(nodeIDs, op.morselSize)

	nWorkers := op.gov.budget(len(morsels)) // registered at the top of Init (#2125)
	metrics.IncCounter(metricParallelAggregateEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelAggregateSerial, 1)
	}

	// Budget==1 inline-serial short-circuit (#2115): run the lone governed worker
	// synchronously on the calling goroutine — no goroutine, no work channel, no
	// context.WithCancel, no pprof.Do. One worker over every morsel is byte-identical
	// to the multi-worker path at nWorkers==1 (see the type doc). An inline error is
	// stashed and surfaced by Next like a worker error, so Init returns nil and Drain
	// wraps it identically ("operator next:"); Close still runs gov.Leave via
	// op.entered. combine() folds the single state on the Next goroutine, unchanged.
	if nWorkers == 1 {
		// Concurrent leaves registered during the walk: the serial plan still
		// beats the morsel path, the walk notwithstanding.
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
		op.ranInline = true
		st, err := op.runMorselsInline(ctx, morsels)
		if err != nil {
			op.inlineErr = err
			//nolint:nilerr // the inline error is stashed in op.inlineErr and returned by Next at parallel_aggregate_scan.go:599, before combine() can reach the nil op.states
			return nil
		}
		op.states = []*workerState{st}
		return nil
	}

	workCh := make(chan aggMorsel, len(morsels))
	for _, m := range morsels {
		workCh <- m
	}
	close(workCh)

	wCtx, cancel := readfail.WithCancel(ctx)
	op.cancel = cancel
	trap := newPanicTrap(cancel)
	op.trap = trap
	op.states = make([]*workerState, nWorkers)
	op.workErr = make(chan error, nWorkers)
	op.wg.Add(nWorkers)

	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			trap.run(wCtx, pprof.Labels("component", "cypher-parallel-aggregate-scan", "worker", fmt.Sprintf("%d", i)), func(ctx context.Context) {
				st, err := op.runWorker(ctx, workCh)
				if err != nil {
					select {
					case op.workErr <- err:
					default:
					}
					return
				}
				op.states[i] = st
			})
		}()
	}
	return nil
}

// startRanged runs the leaf over a source scanned by id ranges (task 3451):
// the governor budget is sized by the range count, and each worker — or, at a
// budget of one with no serial plan, the calling goroutine — takes ranges in
// ascending order, scans each with its own cursor and folds it as a morsel
// whose scan base is the range's first id. Ranges are disjoint and ascending
// and a range of to−from ids holds at most that many rows, so the positions
// keep the serial scan's order, which is all the reducers and the first-seen
// group order compare.
func (op *ParallelAggregateScan) startRanged(ctx context.Context, rm *nodeRangeMorsels) error {
	if rm.n == 0 {
		op.emptyIn = true
		return nil
	}
	nWorkers := op.gov.budget(rm.count())
	metrics.IncCounter(metricParallelAggregateEngage, 1)
	if nWorkers == 1 {
		metrics.IncCounter(metricParallelAggregateSerial, 1)
		if done, err := op.runSerialPlan(ctx, false); done {
			return err
		}
		op.ranInline = true
		st, err := op.runFeed(ctx, rm.feed().nextAggMorsel)
		if err != nil {
			op.inlineErr = err
			//nolint:nilerr // the inline error is stashed in op.inlineErr and returned by Next before combine() can reach the nil op.states
			return nil
		}
		op.states = []*workerState{st}
		return nil
	}

	wCtx, cancel := readfail.WithCancel(ctx)
	op.cancel = cancel
	trap := newPanicTrap(cancel)
	op.trap = trap
	op.states = make([]*workerState, nWorkers)
	op.workErr = make(chan error, nWorkers)
	op.wg.Add(nWorkers)
	for i := range nWorkers {
		go func() {
			defer op.wg.Done()
			trap.run(wCtx, pprof.Labels("component", "cypher-parallel-aggregate-scan", "worker", fmt.Sprintf("%d", i), "mode", "ranges"), func(ctx context.Context) {
				st, err := op.runFeed(ctx, rm.feed().nextAggMorsel)
				if err != nil {
					select {
					case op.workErr <- err:
					default:
					}
					return
				}
				op.states[i] = st
			})
		}()
	}
	return nil
}

// nextAggMorsel is [rangeFeed.nextMorsel] in the aggregate leaf's morsel form.
func (f *rangeFeed) nextAggMorsel(ctx context.Context) (aggMorsel, bool, error) {
	ids, base, ok, err := f.nextMorsel(ctx)
	return aggMorsel{ids: ids, base: base}, ok, err
}

// runSerialPlan switches the leaf to its source's serial plan when the source
// offers one ([serialPlanner]), reporting whether it did. count records the
// engagement metrics, which the post-walk caller has already recorded. A build or
// Init error is the leaf's Init error.
func (op *ParallelAggregateScan) runSerialPlan(ctx context.Context, count bool) (bool, error) {
	plan, ok, err := startSerialPlan(ctx, op.g)
	if !ok {
		return false, nil
	}
	op.serial = plan
	if count {
		metrics.IncCounter(metricParallelAggregateEngage, 1)
		metrics.IncCounter(metricParallelAggregateSerial, 1)
	}
	if err != nil {
		op.initErr = err
	}
	return true, err
}

// aggMorsel is a contiguous slice of node IDs together with its base offset in the
// full scan order, so a worker can tag each row with its global scan index.
type aggMorsel struct {
	ids  []graph.NodeID
	base int64
}

// splitMorselsWithBase partitions ids into contiguous morsels of at most size
// elements, each tagged with its base offset in ids (its first element's scan
// index). Because the morsels are contiguous slices in scan order, base+localOffset
// is exactly the serial scan index of every row.
func splitMorselsWithBase(ids []graph.NodeID, size int) []aggMorsel {
	n := (len(ids) + size - 1) / size
	morsels := make([]aggMorsel, 0, n)
	var base int64
	for len(ids) > 0 {
		end := size
		if end > len(ids) {
			end = len(ids)
		}
		morsels = append(morsels, aggMorsel{ids: ids[:end], base: base})
		base += int64(end)
		ids = ids[end:]
	}
	return morsels
}

// runWorker dequeues morsels, drives the pre-aggregation sub-plan over each, and
// accumulates the worker's private count/min/max partials, tagging each row with
// its global scan index (morsel base + local offset). It returns the accumulated
// state or the first error (sub-plan build/exec, a memory cap, or ctx
// cancellation).
func (op *ParallelAggregateScan) runWorker(ctx context.Context, workCh <-chan aggMorsel) (*workerState, error) {
	return op.runFeed(ctx, func(context.Context) (aggMorsel, bool, error) {
		m, ok := <-workCh
		return m, ok, nil
	})
}

// runFeed is a worker's body over any morsel feed: next returns the worker's
// next morsel, false once there is none, or an error. It accumulates the
// worker's private partial state; see [ParallelAggregateScan.runWorker].
func (op *ParallelAggregateScan) runFeed(ctx context.Context, next func(context.Context) (aggMorsel, bool, error)) (*workerState, error) {
	st := op.newWorkerState()
	defer st.finish()
	var byteB byteBudget
	byteB.set(op.maxBytes, op.estimateRow)
	// One statement memory account per worker (rmp #3378). It is returned when
	// the worker finishes, so the partial tables the merge still reads are not
	// counted again there: the bound covers the accumulation peak, and the merge
	// counts only the groups it creates.
	byteB.begin(ctx, op.groupEntryBytes())
	defer byteB.end()

	for {
		m, ok, err := next(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return st, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := op.runMorsel(ctx, st, &byteB, m); err != nil {
			return nil, err
		}
	}
}

// runMorselsInline runs the single governed worker synchronously over every morsel,
// in scan order, on the calling goroutine — the budget==1 short-circuit (#2115). It
// is the channel-free, goroutine-free twin of [runWorker]: because a lone worker
// dequeues every morsel, iterating the morsel slice is identical to draining the
// pre-filled work channel, so the accumulated state is byte-identical to the
// multi-worker path evaluated at one worker. It shares [runMorsel] and the same
// per-morsel ctx check, so cancellation and the memory caps behave identically.
func (op *ParallelAggregateScan) runMorselsInline(ctx context.Context, morsels []aggMorsel) (*workerState, error) {
	st := op.newWorkerState()
	defer st.finish()
	var byteB byteBudget
	byteB.set(op.maxBytes, op.estimateRow)
	byteB.begin(ctx, op.groupEntryBytes())
	defer byteB.end()

	for _, m := range morsels {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := op.runMorsel(ctx, st, &byteB, m); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// groupEntryBytes is the heap one new group costs beyond its key values, charged
// to the statement memory tracker (rmp #3378).
func (op *ParallelAggregateScan) groupEntryBytes() int64 {
	return memAggGroupBase + memAggPerAggregator*int64(len(op.reducers))
}

// newWorkerState allocates a fresh per-worker partial: the global accumulator slice
// for a group-by-less aggregate, or an empty group table for a GROUP BY aggregate.
func (op *ParallelAggregateScan) newWorkerState() *workerState {
	st := &workerState{}
	if op.globalIn {
		st.global = make([]reducerAcc, len(op.reducers))
	} else {
		st.table = make(map[uint64][]*aggGroup)
	}
	return st
}

// subFor returns the worker's sub-plan pointed at m.ids: the worker's existing one
// re-pointed when it implements [morselRebinder], otherwise a fresh one from the
// factory, closing the previous (rmp #2209).
func (op *ParallelAggregateScan) subFor(st *workerState, m aggMorsel) error {
	if st.rb != nil {
		st.rb.RebindMorsel(m.ids)
		return nil
	}
	if st.sub != nil {
		_ = st.sub.Close()
		st.sub, st.cp, st.chunk = nil, nil, nil
	}
	sub, err := op.factory(m.ids)
	if err != nil {
		return fmt.Errorf("exec: ParallelAggregateScan subplan build: %w", err)
	}
	st.sub = sub
	st.rb, _ = sub.(morselRebinder)
	if cp, ok := sub.(ChunkProducer); ok {
		st.cp = cp
		st.chunk = cp.NewOutputChunk(DefaultChunkCapacity)
	}
	return nil
}

// runMorsel drives the worker's pre-aggregation sub-plan over m.ids, folding each
// row into the worker state. A bare full-node scan emits exactly one row per node
// in morsel order, and so does its 1:1 pre-projection, so the j-th row's global
// scan index is m.base+j on both the row and the chunk path.
func (op *ParallelAggregateScan) runMorsel(ctx context.Context, st *workerState, byteB *byteBudget, m aggMorsel) error {
	if err := op.subFor(st, m); err != nil {
		return err
	}
	if err := st.sub.Init(ctx); err != nil {
		return err
	}
	// The morsel's node references have now been read: the sub-plan's scan leaf
	// collects every id it will emit inside its own Init (AllNodesScan.Init), in
	// one pass over the morsel walker, so the count is known here in O(1) and the
	// row loop below needs no per-record increment. One atomic add per MORSEL —
	// with [DefaultMorselSize] at 1024, one per 1024 node references — is what
	// keeps this off the row path; a per-row atomic on a morsel-parallel scan is a
	// contention defect against CLAUDE.md's mandate 3, measured on the sibling leaf
	// at 18.9% of flat CPU and a hard stop in scaling past four workers (rmp #2649).
	// Charging here rather than after the drain is also what makes the figure exact
	// for a morsel whose loop exits early: the records were read either way.
	op.storageReads.Add(int64(len(m.ids)))

	if st.cp != nil {
		return op.runMorselChunks(ctx, st, byteB, m.base)
	}

	var row Row
	var j int64
	for {
		if j&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ok, err := st.sub.Next(&row)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if slices.ContainsFunc(row, expr.IsNested) {
			// Hashing and comparing a list or map can be long.
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		idx := m.base + j
		j++
		if op.globalIn {
			op.stepAccs(st.global, row, idx)
			continue
		}
		if err := op.stepGroup(st, byteB, row, idx); err != nil {
			return err
		}
	}
	return nil
}

// runMorselChunks is the column-major twin of [runMorsel]'s row loop (rmp #2208):
// it pulls the pre-projection chunk by chunk, exactly as the serial
// [EagerAggregation.WithChunkInput] does, and folds every row at the same global
// scan index the row loop would give it.
//
// A global aggregate folds each reducer over its column directly: count(*) adds the
// row count, count(v) counts the validity bitmap, and min/max over an integer
// column compares the unboxed int64 values, so a property minimum boxes nothing per
// row. Any other column kind boxes each non-NULL cell through [Chunk.BoxCell] and
// takes the same position-carrying step the row path takes. A grouped aggregate
// boxes each row once into a reused buffer and takes the row path's
// [ParallelAggregateScan.stepGroup] unchanged, so grouping identity, caps and
// first-seen positions cannot diverge from it.
//
// Every value reaching a reducer is the one the row-at-a-time pre-projection would
// have produced: the columnar fillers' byte-identity with the row evaluators is
// what the serial columnar aggregation already rests on (see the planner's
// tryBuildColumnarAggInput).
func (op *ParallelAggregateScan) runMorselChunks(ctx context.Context, st *workerState, byteB *byteBudget, base int64) error {
	c := st.chunk
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.Reset()
		n, err := st.cp.FillChunk(c, c.Cap())
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if op.globalIn {
			op.foldGlobalChunk(st.global, c, n, base)
		} else {
			for r := 0; r < n; r++ {
				st.row = c.BoxRow(r, st.row)
				if slices.ContainsFunc(st.row, expr.IsNested) {
					// Hashing and comparing a list or map can be long.
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if err := op.stepGroup(st, byteB, st.row, base+int64(r)); err != nil {
					return err
				}
			}
		}
		base += int64(n)
	}
}

// foldGlobalChunk folds the first n rows of c, whose first row sits at global scan
// index base, into the global accumulators. The argument of reducer i is chunk
// column nKeys+i; a column the chunk lacks reads as all-NULL, as on the row path.
func (op *ParallelAggregateScan) foldGlobalChunk(accs []reducerAcc, c *Chunk, n int, base int64) {
	for i, kind := range op.reducers {
		col := op.nKeys + i
		acc := &accs[i]
		if kind == ReduceCountStar {
			acc.count += int64(n)
			continue
		}
		if col >= c.NumCols() {
			continue
		}
		switch kind {
		case ReduceCount:
			for r := 0; r < n; r++ {
				if c.IsValid(col, r) {
					acc.count++
				}
			}
		case ReduceMin, ReduceMax:
			isMax := kind == ReduceMax
			if c.IsInt64Column(col) {
				data, valid, allValid := c.Int64Column(col)
				for r := 0; r < n; r++ {
					if allValid || BitSet(valid, r) {
						acc.stepInt(data[r], base+int64(r), isMax)
					}
				}
				continue
			}
			for r := 0; r < n; r++ {
				if v := c.BoxCell(col, r); !expr.IsNull(v) {
					acc.stepValue(v, base+int64(r), isMax)
				}
			}
		}
	}
}

// stepAccs folds one pre-aggregation row (at global scan index idx) into accs, one
// reducer at a time. The argument for reducer i is at row column nKeys+i.
func (op *ParallelAggregateScan) stepAccs(accs []reducerAcc, row Row, idx int64) {
	for i, kind := range op.reducers {
		col := op.nKeys + i
		v := expr.Value(expr.Null)
		if col < len(row) {
			v = row[col]
		}
		switch kind {
		case ReduceCountStar:
			accs[i].count++
		case ReduceCount:
			if !expr.IsNull(v) {
				accs[i].count++
			}
		case ReduceMin, ReduceMax:
			if !expr.IsNull(v) {
				accs[i].stepValue(v, idx, kind == ReduceMax)
			}
		}
	}
}

// stepGroup folds one pre-aggregation row (at global scan index idx) into the
// worker's group table, opening a new group — and boxing its key — only on first
// sight, exactly mirroring [EagerAggregation.getOrCreate]: the maxGroups check then
// the byte-budget charge, both before creation. The grouping identity is
// [expr.HashRowEquivalent] + [rowsEqual], the same the serial path uses.
func (op *ParallelAggregateScan) stepGroup(st *workerState, byteB *byteBudget, row Row, idx int64) error {
	keyVals := make([]expr.Value, op.nKeys)
	for i := 0; i < op.nKeys; i++ {
		if i < len(row) {
			keyVals[i] = row[i]
		} else {
			keyVals[i] = expr.Null
		}
	}
	h := expr.HashRowEquivalent(keyVals)
	bucket := st.table[h]
	for _, g := range bucket {
		if rowsEqual(g.keyVals, keyVals) {
			op.stepAccs(g.accs, row, idx)
			if idx < g.firstPos {
				g.firstPos = idx
			}
			return nil
		}
	}
	if st.groups >= op.maxGroups {
		return ErrAggMemoryExceeded
	}
	if byteB.charge(keyVals) {
		return byteB.fail(ErrAggMemoryExceeded)
	}
	g := &aggGroup{keyVals: keyVals, accs: make([]reducerAcc, len(op.reducers)), firstPos: idx}
	op.stepAccs(g.accs, row, idx)
	st.table[h] = append(bucket, g)
	st.groups++
	return nil
}

// betterMin reports whether value v at global scan index idx should replace the
// current minimum cur held at index curPos: a strictly smaller value, or an equal
// value (Compare == 0) that wins [betterTie]. The serial [funcs.MinAgg] keeps the
// same canonical representative, so the combine is byte-identical to serial.
func betterMin(v expr.Value, idx int64, cur expr.Value, curPos int64) bool {
	c := expr.Compare(v, cur)
	return c < 0 || (c == 0 && betterTie(v, idx, cur, curPos))
}

// betterMax is the symmetric rule for the maximum: a strictly greater value, or an
// equal value that wins [betterTie].
func betterMax(v expr.Value, idx int64, cur expr.Value, curPos int64) bool {
	c := expr.Compare(v, cur)
	return c > 0 || (c == 0 && betterTie(v, idx, cur, curPos))
}

// betterTie breaks a Compare-tie between v (at idx) and cur (at curPos): the
// canonical representative wins ([canonicalBefore], rmp #2124); between two
// identical representations the lower scan index wins, which keeps the combine
// associative and commutative without changing the value it returns.
func betterTie(v expr.Value, idx int64, cur expr.Value, curPos int64) bool {
	if canonicalBefore(v, cur) {
		return true
	}
	if canonicalBefore(cur, v) {
		return false
	}
	return idx < curPos
}

// combineAcc folds a source partial src into the destination dst for reducer kind.
// count adds; min/max apply the same position-carrying tie-break as the per-row
// step, so the combine is associative and commutative and its representative is the
// serial one.
func combineAcc(dst *reducerAcc, src reducerAcc, kind AggReducerKind) {
	switch kind {
	case ReduceCountStar, ReduceCount:
		dst.count += src.count
	case ReduceMin:
		if src.val != nil && (dst.val == nil || betterMin(src.val, src.pos, dst.val, dst.pos)) {
			dst.val, dst.pos = src.val, src.pos
		}
	case ReduceMax:
		if src.val != nil && (dst.val == nil || betterMax(src.val, src.pos, dst.val, dst.pos)) {
			dst.val, dst.pos = src.val, src.pos
		}
	}
}

// resultValue renders a reducer's final accumulator into the output value: an
// IntegerValue count, or the retained min/max value (NULL when no non-NULL value
// was seen) — identical to the serial [funcs.CountAgg]/[funcs.MinAgg]/[funcs.MaxAgg]
// Result.
func resultValue(acc reducerAcc, kind AggReducerKind) expr.Value {
	switch kind {
	case ReduceCountStar, ReduceCount:
		return expr.IntegerValue(acc.count)
	default: // ReduceMin / ReduceMax
		if acc.val == nil {
			return expr.Null
		}
		return acc.val
	}
}

// Next emits the aggregation result. The first call joins every worker (wg.Wait),
// surfaces the first worker error, combines the per-worker partials, and builds the
// output rows; subsequent calls stream them.
func (op *ParallelAggregateScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.initErr != nil {
		return false, op.initErr
	}
	if op.serial != nil {
		return op.serial.Next(out)
	}

	if !op.joined {
		op.wg.Wait() // happens-before: every worker has written its state
		op.trap.rethrow()
		op.joined = true
		if op.inlineErr != nil { // budget==1 inline path failed; surface as a worker error
			return false, op.inlineErr
		}
		select {
		case err := <-op.workErr:
			return false, err
		default:
		}
		rows, err := op.combine()
		if err != nil {
			return false, err
		}
		op.out = rows
	}

	if op.pos >= len(op.out) {
		return false, nil
	}
	*out = op.out[op.pos]
	op.pos++
	return true, nil
}

// combine folds the per-worker partials into the final result rows. For a global
// aggregate it produces exactly one row (the combined accumulators, or the neutral
// row when the input was empty). For a group-by aggregate it merges same-identity
// groups under the exact serial grouping comparator and emits one row per group in
// ascending first-seen order — the serial group-creation order.
func (op *ParallelAggregateScan) combine() ([]Row, error) {
	if op.globalIn {
		accs := make([]reducerAcc, len(op.reducers))
		for _, st := range op.states {
			if st == nil {
				continue
			}
			for i := range op.reducers {
				combineAcc(&accs[i], st.global[i], op.reducers[i])
			}
		}
		row := make(Row, len(op.reducers))
		for i := range op.reducers {
			row[i] = resultValue(accs[i], op.reducers[i])
		}
		return []Row{row}, nil
	}

	if op.emptyIn {
		return nil, nil // group-by over empty input ⇒ zero groups ⇒ zero rows
	}

	merged := make(map[uint64][]*aggGroup)
	var order []*aggGroup
	var mergedGroups int
	var byteB byteBudget
	byteB.set(op.maxBytes, op.estimateRow)
	byteB.begin(op.ctx, op.groupEntryBytes())
	defer byteB.end()

	for _, st := range op.states {
		if st == nil {
			continue
		}
		for h, bucket := range st.table {
			for _, wg := range bucket {
				dst := findGroup(merged[h], wg.keyVals)
				if dst == nil {
					if mergedGroups >= op.maxGroups {
						return nil, ErrAggMemoryExceeded
					}
					if byteB.charge(wg.keyVals) {
						return nil, byteB.fail(ErrAggMemoryExceeded)
					}
					dst = &aggGroup{keyVals: wg.keyVals, accs: make([]reducerAcc, len(op.reducers)), firstPos: wg.firstPos}
					merged[h] = append(merged[h], dst)
					order = append(order, dst)
					mergedGroups++
				}
				for i := range op.reducers {
					combineAcc(&dst.accs[i], wg.accs[i], op.reducers[i])
				}
				if wg.firstPos < dst.firstPos {
					dst.firstPos = wg.firstPos
				}
			}
		}
	}

	// Emit in ascending first-seen scan index: the serial group-creation order.
	// firstPos values are distinct across groups (each group's first row is a
	// distinct node with a distinct scan index), so the sort is total and
	// deterministic run-to-run.
	sort.Slice(order, func(i, j int) bool { return order[i].firstPos < order[j].firstPos })

	rows := make([]Row, len(order))
	for gi, g := range order {
		row := make(Row, op.nKeys+len(op.reducers))
		copy(row, g.keyVals)
		for i := range op.reducers {
			row[op.nKeys+i] = resultValue(g.accs[i], op.reducers[i])
		}
		rows[gi] = row
	}
	return rows, nil
}

// findGroup returns the group in bucket whose key is equivalent to keyVals (the
// exact serial grouping comparator), or nil. It is the merge-phase counterpart of
// the per-worker collision search.
func findGroup(bucket []*aggGroup, keyVals []expr.Value) *aggGroup {
	for _, g := range bucket {
		if rowsEqual(g.keyVals, keyVals) {
			return g
		}
	}
	return nil
}

// storageAccesses reports the node references this leaf's workers consumed. It
// implements the storageAccessCounter marker in profile.go, so PROFILE renders
// this operator's cell as MEASURED rather than as the UNKNOWN "?" it printed
// between rmp #2760 and #2762 — and the bare 0 it printed before #2760.
//
// # Why the emitted row count could never have been this number
//
// This leaf emits one row per GROUP (or exactly one for a global aggregate) while
// walking the whole node source, so [StorageRecordScan]'s derivation — one record
// read per row emitted — is not merely imprecise here but unrelated: on 2000 nodes
// grouped into 100 buckets it would report 100. That is why the leaf never carried
// that marker and why the figure had to be counted.
//
// # What it counts, exactly
//
// One access per node reference the operator's access path yielded and a worker
// consumed. Init walks the node source once, on the calling goroutine, and splits
// that walk into disjoint contiguous morsels covering it exactly;
// [ParallelAggregateScan.runMorsel] charges each morsel's length once, after the
// sub-plan's scan leaf has read it. So a completed scan reports the same figure
// the serial pipeline's own scan reports over the same graph, which is the parity
// rmp #2762 restored.
//
// The budget==1 inline path is counted identically: it shares runMorsel, so the
// figure does not depend on whether the governor spawned goroutines.
//
// A node reference is counted ONCE even though two phases touch it — Init's walk
// of the access path, and the morsel scan's re-read of the slice Init already owns.
// Charging both would put the parallel plan at 2N against the serial plan's N for
// identical work, a threshold-dependent figure of exactly the kind this task removed.
//
// Init does NOT reset the counter, which is [storageAccessCounter]'s documented
// contract: the figure covers the operator's whole lifetime, including any Init it
// has been restarted by.
func (op *ParallelAggregateScan) storageAccesses() int64 { return op.storageReads.Load() }

// Close cancels any still-running workers and joins them. It is idempotent and safe
// whether or not Next was ever called.
func (op *ParallelAggregateScan) Close() error {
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
