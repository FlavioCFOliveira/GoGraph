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
// caller owns and never mutates. It is called only between a drained or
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
