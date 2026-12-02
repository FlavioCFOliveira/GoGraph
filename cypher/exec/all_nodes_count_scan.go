package exec

// all_nodes_count_scan.go — AllNodesCountScan operator (#2113 / #2066).
//
// AllNodesCountScan is the full-node-scan counterpart of [LabelCountScan] (#2004):
// a leaf specialised for the single shape a direct count read can serve while
// staying BIT-IDENTICAL to the serial [AllNodesScan] + [EagerAggregation]
// pipeline — a group-by-less count(*) / count(<scan-var>) over a bare full-node
// scan. It emits exactly one row carrying the graph's live-node count, read from
// the maintained live-order counter in O(1), without walking a single node.
//
// # Why the direct read equals the serial count
//
// The serial pipeline for `MATCH (n) RETURN count(*)` is EagerAggregation(count)
// over AllNodesScan, whose WalkNodeIDs skips tombstones and therefore emits exactly
// one row per LIVE node — LiveOrder() of them. count(*) counts rows; count(n)
// counts non-null bindings, and every row of a bare scan binds a non-null node, so
// both equal that same live count. AllNodesCountScan reads LiveOrder() directly, so
// its single output row is bit-identical to what the serial aggregation computes.
//
// The planner tries it before the morsel-parallel [ParallelCountScan] at every
// graph size (rmp #3192), so the O(1) read answers whenever the counter is exact.
//
// # Parallel fallback walk
//
// When the counter declines, Init walks every live node. Above the parallel-scan
// threshold the planner attaches a [ParallelCountScan] builder through
// [AllNodesCountScan.SetParallelWalk], and the walk is delegated to it: the same
// [ParallelGovernor], the same morsel source, and the same [collectNodeIDs]
// budget logic as the standalone parallel count (rmp #3195). Without a builder —
// below the threshold, or with the parallel path disabled — the walk stays serial.
//
// # Db-hits
//
// The O(1) read is ONE count-store read and the fallback walk reads every live
// node id, so the figure this operator reports depends on which path Init took.
// That is why it implements [storageAccessCounter] rather than a type-level
// marker, which cannot express a per-path answer — see
// [AllNodesCountScan.storageAccesses] (rmp #2777, #2789).
//
// # Bounded resources
//
// The O(1) path and the serial walk spawn no goroutines and allocate nothing per
// node. The count is read once in Init; Next emits a single row from a fixed
// backing buffer. Since rmp #2777 the struct also carries one int64 of db-hits
// accounting, written once per Init. The parallel walk builds one
// [ParallelCountScan] per walk and drives it to completion and Close inside Init,
// so its workers and its governor registration never outlive Init.
//
// # Concurrency contract
//
// AllNodesCountScan is NOT safe for concurrent use (the caller drives
// Init/Next/Close from a single goroutine). The parallel walk's workers are
// private to one Init and joined before it returns. Init reads the live-order counter,
// which the read-path driver observes under the graph's visibility barrier, so the
// count reflects a consistent snapshot.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// liveNodeCounter is the fast path a [nodeWalker] may implement to report the exact
// number of live (tombstone-excluded) nodes a whole-graph WalkNodeIDs would yield,
// without materialising them. The live LPG walker implements it; a walker that
// cannot answer directly (ok == false, e.g. a morsel-restricted walker or a test
// stub) makes AllNodesCountScan fall back to a single WalkNodeIDs count pass, which
// yields the identical value.
type liveNodeCounter interface {
	LiveNodeCount() (int64, bool)
}

// AllNodesCountScan is a Volcano leaf operator that computes a group-by-less count
// over a bare full-node scan by reading the graph's live-node count directly. It
// emits exactly one row with a single [expr.IntegerValue] column carrying that
// count.
//
// AllNodesCountScan is NOT safe for concurrent use.
type AllNodesCountScan struct {
	g     nodeWalker
	ctx   context.Context //nolint:containedctx // stored for the per-Next ctx check
	buf   [1]expr.Value   // fixed backing buffer — zero-alloc per Next
	count int64
	// hits is the db-hits figure over this operator's whole lifetime: one per
	// count-store read the O(1) path made, plus the node references every
	// FALLBACK walk consumed — see [AllNodesCountScan.storageAccesses].
	hits    int64
	emitted bool
	// parallel builds the [ParallelCountScan] the fallback walk delegates to;
	// nil keeps the walk serial. See [AllNodesCountScan.SetParallelWalk].
	parallel func() *ParallelCountScan
}

// NewAllNodesCountScan creates an AllNodesCountScan over g.
func NewAllNodesCountScan(g nodeWalker) *AllNodesCountScan {
	return &AllNodesCountScan{g: g}
}

// SetParallelWalk makes the fallback walk run through the [ParallelCountScan]
// that build returns, instead of serially (rmp #3195). Init calls build only when
// the counter declines, once per fallback walk, so the O(1) path never pays for
// it. The returned scan must count the same node source as this operator. A nil
// build restores the serial walk. Call it before Init.
func (op *AllNodesCountScan) SetParallelWalk(build func() *ParallelCountScan) {
	op.parallel = build
}

// Init reads the live-node count once. It prefers the O(1) direct counter when g
// supports it and otherwise falls back to a single WalkNodeIDs count pass — both
// yield the same tombstone-excluded live count.
//
// The O(1) path charges one db-hit for its count-store read; the fallback charges
// the node references it consumed. See [AllNodesCountScan.storageAccesses].
func (op *AllNodesCountScan) Init(ctx context.Context) error {
	op.ctx = ctx
	op.emitted = false
	if err := ctx.Err(); err != nil {
		return err
	}
	metrics.IncCounter(metricAllNodesCountEngage, 1)
	if lc, ok := op.g.(liveNodeCounter); ok {
		if n, ok := lc.LiveNodeCount(); ok {
			op.count = n
			op.hits++ // one count-store read (rmp #2789)
			return nil
		}
	}
	// Fallback: count live node IDs by a single walk. Identical result, O(N) once.
	metrics.IncCounter(metricAllNodesCountFallback, 1)
	if op.parallel != nil {
		return op.parallelWalk(ctx)
	}
	// The walk honours ctx cancellation every 4096 nodes, matching AllNodesScan.
	var n int64
	var cancelled bool
	op.g.WalkNodeIDs(func(_ graph.NodeID) bool {
		if n%4096 == 0 && ctx.Err() != nil {
			cancelled = true
			return false
		}
		n++
		return true
	})
	// The walk read n node references, and it read them whether or not it ran to
	// completion, so the charge is made before the cancellation check rather than
	// after it. ACCUMULATED, never assigned: [storageAccessCounter] specifies a
	// whole-lifetime figure, so a re-driving parent that takes the fallback twice
	// is charged for both walks.
	op.hits += n
	if cancelled {
		return ctx.Err()
	}
	op.count = n
	return nil
}

// parallelWalk counts the live nodes through a fresh [ParallelCountScan], driven
// to its single row and closed before it returns, so no worker and no governor
// registration outlives Init. A fresh scan per walk keeps no state, an Init
// error included, across re-Inits.
//
// The db-hits charge is the node references the scan's workers consumed, which is
// the figure the serial walk charges for the same nodes. The scan's own serial
// plan, taken at a one-worker budget, is never built under PROFILE (cypher's
// withSerialPlan), so on the only runs that read the figure it is always the
// workers that walked.
func (op *AllNodesCountScan) parallelWalk(ctx context.Context) error {
	par := op.parallel()
	var (
		row Row
		n   int64
	)
	err := par.Init(ctx)
	if err == nil {
		var ok bool
		ok, err = par.Next(&row)
		switch {
		case err != nil:
		case !ok || len(row) != 1:
			err = errors.New("exec: AllNodesCountScan parallel walk emitted no count row")
		default:
			iv, isInt := row[0].(expr.IntegerValue)
			if !isInt {
				err = fmt.Errorf("exec: AllNodesCountScan parallel walk emitted %T, want IntegerValue", row[0])
			}
			n = int64(iv)
		}
	}
	cerr := par.Close()
	// Charged before any error check, as the serial walk charges a cancelled walk:
	// the references were read whether or not the walk completed. ACCUMULATED, as
	// [storageAccessCounter] specifies a whole-lifetime figure.
	op.hits += par.storageAccesses()
	if cxErr := ctx.Err(); cxErr != nil {
		// The serial walk's cancellation error, unwrapped, whichever arm ran.
		return cxErr
	}
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	op.count = n
	return nil
}

// storageAccesses reports the node references this leaf actually read. It
// implements the storageAccessCounter marker in profile.go, so PROFILE renders a
// MEASURED figure here instead of the "?" this operator printed until rmp #2777.
//
// The figure is PATH-AWARE, and that is the whole reason the operator can be
// counted at all:
//
//   - On the O(1) path — [liveNodeCounter] answers — it is ONE: Init made one
//     count-store read and read no node reference. One is what the incumbent
//     charges for the same read: Neo4j 5.26.0 routes NodeCountFromCountStore's
//     every nodeCountByCountStore call through singleDbHit
//     (community/cypher/interpreted-runtime/…/interpreted/DelegatingQueryContext.scala:596),
//     which the profiling query context counts once
//     (…/interpreted/profiler/Profiler.scala:208-215). Until rmp #2789 this path
//     reported a measured 0; user decision D4 adopted the per-read charge once the
//     source confirmed it.
//   - On the FALLBACK — the counter declines and Init walks WalkNodeIDs — it is
//     one per node id the walk consumed, serially or by the parallel walk's
//     workers ([AllNodesCountScan.parallelWalk]). That is the same figure the equivalent
//     [AllNodesScan] reports for the same work, since that leaf's [StorageRecordScan]
//     contract charges one node reference per emitted row and a bare scan emits one
//     row per live node. The two are asserted EQUAL on the same graph by
//     cypher.TestProfileDbHits_CountStoreLeaves, so this figure is checked against
//     an independent oracle rather than against itself.
//
// # Why not a type-level zero
//
// [noStorageAccess] is a claim about the OPERATOR, and this operator's answer
// depends on which path Init took, so the marker cannot state it: it would
// publish one figure for both a single counter read and a walk of every live
// node. The 2026-09-03 honesty audit judged a flat 0 defensible for the
// count-store leaves; rmp #2760 classified them UNKNOWN on the strength of the
// uncounted fallback, and rmp #2777 settled it by measuring that fallback rather
// than reasoning about it.
//
// The fallback is NOT hypothetical. [github.com/FlavioCFOliveira/GoGraph/graph/lpg.ReadView.LiveNodeCountExact]
// declines whenever a node-life record is invisible to the reader's snapshot, so a
// plain `MATCH (n) RETURN count(*)` takes the walk whenever ANY other transaction
// holds an uncommitted create or delete — an ordinary state under concurrency, not
// a corner. MEASURED on a 64-node graph with one uncommitted `CREATE (x:N)` open in
// another transaction: the walk ran and consumed 64 node ids, against the single
// counter read on the same query over the same graph with the substrate drained
// (rmp #2777).
//
// # Cost when PROFILE is off
//
// One integer add per Init. On the fallback n is the counter the walk already
// maintains in order to produce the count itself, so this is the first shape
// [storageAccessCounter]'s admission rule allows — the counter ALREADY EXISTS for
// the operator's own reasons — and there is no per-record increment anywhere. The
// fast path adds one increment per Init, never per record. The parallel walk
// reads [ParallelCountScan]'s own per-morsel counter once, after its workers join.
//
// Init does NOT reset it, which is [storageAccessCounter]'s documented contract.
func (op *AllNodesCountScan) storageAccesses() int64 { return op.hits }

// Next emits the single count row on its first call and reports end-of-stream
// thereafter.
func (op *AllNodesCountScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.emitted {
		return false, nil
	}
	op.emitted = true
	op.buf[0] = expr.IntegerValue(op.count)
	*out = op.buf[:]
	return true, nil
}

// Close releases resources held by the operator. AllNodesCountScan holds none, so
// Close is a no-op and is safe to call whether or not Next was ever called.
func (op *AllNodesCountScan) Close() error { return nil }
