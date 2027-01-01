package exec

// parallel.go — shared morsel primitives for the parallel scan operators.
//
// The standalone ParallelScan leaf operator that once lived here was dead
// scaffolding (no planner call site; it bypassed the ParallelGovernor and was
// exercised only by a flaky NumGoroutine-based test) and was removed (rmp
// #2019). The live parallel leaves — ParallelScanProject and ParallelCountScan
// (parallel_scan_project.go) — remain and share the two primitives kept here:
// DefaultMorselSize and splitMorsels.

import (
	"context"
	"runtime"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// DefaultMorselSize is the number of NodeIDs processed per worker goroutine
// per scheduling quantum. Sized to fill roughly one or two cache lines of
// work before touching a channel.
const DefaultMorselSize = 1024

// splitMorsels partitions ids into chunks of at most size elements.
func splitMorsels(ids []graph.NodeID, size int) [][]graph.NodeID {
	n := (len(ids) + size - 1) / size
	morsels := make([][]graph.NodeID, 0, n)
	for len(ids) > 0 {
		end := size
		if end > len(ids) {
			end = len(ids)
		}
		morsels = append(morsels, ids[:end])
		ids = ids[end:]
	}
	return morsels
}

// morselRebinder is implemented by a morsel sub-plan that can be pointed at
// another morsel and initialised again instead of being rebuilt (rmp #2209). A
// [SubplanFactory] or [AggInputFactory] whose operator implements it is called
// once per WORKER: for every later morsel the worker calls RebindMorsel and then
// Init on the same tree, and Closes it once, when the worker finishes. A sub-plan
// that does not implement it is built, driven and closed once per morsel.
//
// RebindMorsel must make the next Init scan exactly ids, a non-empty slice the
// caller owns and does not mutate until that run has drained; a worker of a
// range-scanned source ([nodeRangeSource]) then refills the same backing array
// for its next morsel and rebinds it. It is called only between a drained or
// never-initialised run and the next Init, on the worker goroutine that owns the
// sub-plan, so it needs no synchronisation.
//
// The interface is unexported and its method exported, so a sub-plan type in
// another package (the planner's) can satisfy it without widening this package's
// API.
type morselRebinder interface {
	RebindMorsel(ids []graph.NodeID)
}

// oneRowPerNoder is implemented by a [SubplanFactory] sub-plan that emits exactly
// one row per live node of its morsel — a projection with no filter. The
// budget==1 inline path of [ParallelScanProject] reports a row-count hint only
// for such a sub-plan, mirroring the serial pipeline, whose scan forwards a hint
// through a Project but not through a Filter (rmp #2209). Like [morselRebinder]
// it is unexported with an exported method, so the planner's sub-plan type can
// satisfy it.
type oneRowPerNoder interface {
	EmitsOneRowPerNode() bool
}

// serialPlanner is implemented by a morsel leaf's node source when it can also
// build the serial plan the leaf replaces (rmp #2209, #2125). At a governor
// budget of one worker a morsel-parallel leaf has nothing to gain and pays for
// collecting and partitioning its input, re-checking every id in its morsel scan
// and charging its own result budget — measured at 1.25x the serial pipeline at
// GOMAXPROCS=1 even after its sub-plan was built once per worker. Such a leaf
// therefore runs the serial plan instead, so at budget 1 it IS the serial
// pipeline: same operators, same rows, same cost. Like [morselRebinder] the
// interface is unexported with an exported method, so the planner's source type
// can satisfy it.
//
// SerialPlan returns a fresh, un-initialised operator tree emitting exactly the
// leaf's output rows in the leaf's column layout. It is called at most once per
// Init, on the goroutine that drives the leaf.
type serialPlanner interface {
	SerialPlan() (Operator, error)
}

// serialDelegator is implemented by a morsel leaf that, once initialised, may be
// running a serial plan in its place ([serialPlanner]). serialDelegate returns
// that plan, or nil when the leaf runs its own path. A [ResultSet] whose root is
// such a leaf drives the returned plan's Next directly, so at a budget of one
// worker the per-row path is the serial pipeline's, with no forwarding call
// (rmp #3194). The leaf stays the root for Close and for the row-count hint.
type serialDelegator interface {
	serialDelegate() Operator
}

// startSerialPlan builds and initialises g's serial plan when g offers one. ok
// reports whether it did; plan is non-nil whenever it must be Closed, including
// when Init failed.
func startSerialPlan(ctx context.Context, g nodeWalker) (plan Operator, ok bool, err error) {
	sp, has := g.(serialPlanner)
	if !has {
		return nil, false, nil
	}
	plan, err = sp.SerialPlan()
	if err != nil {
		return nil, true, err
	}
	return plan, true, plan.Init(ctx)
}

// collectCheckEvery is how many ids [collectNodeIDs] collects between two checks
// of the context and of the governor budget once the walk has passed its first
// collectCheckEvery ids. Before that the checks run at collectFirstCheck ids and
// then at every doubling of the count (rmp #3193): a leaf that started alone sees
// its peers register within the first few thousand ids, and every id it walks
// before it notices is wasted.
const (
	collectFirstCheck = 256
	collectCheckEvery = 4096
)

// nextCollectCheck returns the id count at which [collectNodeIDs] runs its next
// check, after the one at count.
func nextCollectCheck(count int) int {
	switch {
	case count == 0:
		return collectFirstCheck
	case count < collectCheckEvery:
		return count * 2
	default:
		return count + collectCheckEvery
	}
}

// collectNodeIDs collects every id g yields, on the calling goroutine, for a
// morsel leaf's Init, into a buffer taken from gov's pool. The caller owns the
// returned buffer and hands it back with [ParallelGovernor.putIDBuf] once nothing
// reads the ids any more — after its workers have finished. It checks ctx at the
// points [nextCollectCheck] names and returns its error on cancellation.
//
// When g offers a serial plan ([serialPlanner]) it also re-reads gov's budget at
// those points and abandons the walk — abandoned true, buf nil — as soon as the
// budget is one (rmp #2125). A leaf computes its budget before the walk from the
// leaves then in flight; when it started alone and peers registered a moment
// later, the budget it walks for is already stale. The profile of 8 concurrent
// queries on 10 cores attributed the parallel arm's loss against serial to such
// walks: their CPU, and the garbage collection their id slices, sized to the whole
// input, drove. Checking early bounds the walk, and an abandoned walk returns its
// buffer to the pool instead of leaving it to the collector (rmp #3193).
//
// presize grows the buffer towards g's LiveOrderHint once the walk has passed
// collectCheckEvery ids, by a factor of four at a time, so a walk abandoned part
// way never grows the buffer to the whole input. A pooled buffer that already
// holds the hint is never grown.
func collectNodeIDs(ctx context.Context, g nodeWalker, gov *ParallelGovernor, presize bool) (buf *idBuf, abandoned bool, err error) {
	_, canSerial := g.(serialPlanner)
	hint := 0
	if presize {
		if h, ok := g.(interface{ LiveOrderHint() int }); ok {
			hint = h.LiveOrderHint()
		}
	}
	gomax := runtime.GOMAXPROCS(0)
	buf = gov.getIDBuf()
	ids := buf.ids
	if first := min(hint, collectCheckEvery); first > cap(ids) {
		ids = make([]graph.NodeID, 0, first)
	}
	var count, next int
	g.WalkNodeIDs(func(id graph.NodeID) bool {
		if count == next {
			if err = ctx.Err(); err != nil {
				return false
			}
			if count > 0 {
				if canSerial && gov.budgetFor(gomax, 0) == 1 {
					abandoned = true
					return false
				}
				if count >= collectCheckEvery && hint > cap(ids) {
					grown := make([]graph.NodeID, len(ids), min(hint, 4*cap(ids)))
					copy(grown, ids)
					ids = grown
				}
			}
			next = nextCollectCheck(count)
		}
		ids = append(ids, id)
		count++
		return true
	})
	buf.ids = ids
	if err != nil || abandoned {
		gov.putIDBuf(buf)
		return nil, abandoned, err
	}
	return buf, false, nil
}
