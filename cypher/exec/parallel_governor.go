package exec

// parallel_governor.go — ParallelGovernor (#1705).
//
// Adaptive intra-query parallelism for the morsel-parallel leaves
// (ParallelCountScan #1672, ParallelScanProject #1682). Each leaf, before it
// launches workers, asks the engine-shared governor how many workers it may use
// given how many parallel leaves are already running across all concurrent
// queries on the same Engine. This bounds the TOTAL worker goroutines near
// GOMAXPROCS instead of letting N concurrent queries each spawn GOMAXPROCS
// workers (N×GOMAXPROCS), which oversubscribes the cores and made large-graph
// parallel scans REGRESS past 4 cores under concurrent load (2026-06-24 audit).

import (
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// ParallelGovernor bounds intra-query parallelism across the concurrently
// executing queries that share one Engine. A morsel-parallel leaf registers on
// Init via [ParallelGovernor.Enter] (which returns its worker budget) and
// deregisters on Close via [ParallelGovernor.Leave].
//
// The budget is GOMAXPROCS divided by the number of parallel leaves currently
// in flight (including the caller), clamped to [1, morsels]:
//
//   - a single parallel query in flight gets the full GOMAXPROCS workers — no
//     change from the prior unconditional behaviour, so single-query latency is
//     unaffected;
//   - N concurrent parallel queries each get ~GOMAXPROCS/N workers, so the
//     aggregate worker count stays near GOMAXPROCS and the scheduler/cache
//     thrash of N×GOMAXPROCS goroutines is avoided.
//
// # When a leaf counts as in flight
//
// The in-package leaves register at the START of Init, before the O(n) walk that
// collects their node IDs, and compute their budget only after that walk, from the
// count as it stands then (rmp #2125). The earlier design registered and sampled in
// one step after the walk, so of N queries started together the first to finish
// its walk saw itself alone and took the full GOMAXPROCS budget, the second took
// half, and so on: at 8 concurrent queries on 10 cores that could grant up to 25
// workers, and the parallel arm measured 8.6% slower than serial (rmp #2115). Registering first widens
// the window in which concurrent leaves see each other from an instant to a whole
// walk, so leaves started together divide the machine between them.
//
// The count is still a sample, not a reservation: a leaf that computed its budget
// before a later query registered keeps the larger budget until it finishes. That
// residue is bounded by one leaf's run time and is deliberate — the governor need
// only prevent sustained N×GOMAXPROCS over-subscription, not divide the machine
// exactly. Worker count never affects results, only timing, so the governor has no
// ACID or openCypher-TCK impact.
//
// A nil *ParallelGovernor is valid and means "unbounded" — every leaf gets the
// full GOMAXPROCS budget and no count is tracked. This preserves the prior
// behaviour for any caller that constructs an operator without a governor (the
// public BuildPlan path and the operator unit tests).
//
// # Input buffers
//
// The governor also pools the node-id buffers the leaves collect their input into
// (rmp #3193). Near the core count most leaves start a walk, see their peers
// register and abandon it for the serial plan; each abandoned walk used to leave
// behind an id slice already grown to the whole input, and the garbage collection
// that drove cost the parallel arm more than the walks themselves. A leaf returns
// its buffer when it closes, after its workers have finished reading it, and an
// abandoned walk returns it at once. The pool is a [sync.Pool], so a buffer no
// query reuses is released by the garbage collector.
//
// ParallelGovernor is safe for concurrent use by any number of goroutines. It
// must not be copied after first use.
type ParallelGovernor struct {
	inflight atomic.Int64
	idBufs   sync.Pool // of *idBuf
}

// idBuf is a pooled node-id buffer. The pointer is what the pool holds, so
// returning a buffer allocates nothing.
type idBuf struct {
	ids []graph.NodeID
}

// getIDBuf returns an empty id buffer, reusing a pooled one when available. A nil
// governor pools nothing and returns a fresh buffer.
func (g *ParallelGovernor) getIDBuf() *idBuf {
	if g != nil {
		if b, ok := g.idBufs.Get().(*idBuf); ok {
			b.ids = b.ids[:0]
			return b
		}
	}
	return &idBuf{}
}

// putIDBuf returns b to the pool. The caller must not read b, or any slice of
// b.ids, afterwards. It is nil-safe in both the governor and b.
func (g *ParallelGovernor) putIDBuf(b *idBuf) {
	if g == nil || b == nil || cap(b.ids) == 0 {
		return
	}
	g.idBufs.Put(b)
}

// Enter registers one parallel leaf and returns its worker budget, an integer
// in [1, morsels]. It MUST be paired with exactly one [ParallelGovernor.Leave]
// (deferred in the operator's Close). On a nil governor it returns the full
// GOMAXPROCS budget (clamped to morsels) without tracking anything.
//
// morsels is the number of work units the leaf has to distribute; the budget is
// never larger than that (more workers than morsels would leave workers idle).
func (g *ParallelGovernor) Enter(morsels int) int {
	g.register()
	return g.budget(morsels)
}

// register counts one parallel leaf as in flight without computing its budget. A
// leaf calls it at the start of Init, before collecting its input, so a concurrent
// leaf computing its own budget meanwhile already counts it. It MUST be paired
// with exactly one [ParallelGovernor.Leave]. A nil governor tracks nothing.
func (g *ParallelGovernor) register() {
	if g != nil {
		g.inflight.Add(1)
	}
}

// budget returns the worker budget, in [1, morsels], of a leaf that is already
// registered: GOMAXPROCS divided by the number of leaves in flight at the time of
// the call, the caller included. On a nil governor it is GOMAXPROCS clamped to
// morsels.
func (g *ParallelGovernor) budget(morsels int) int {
	return g.budgetFor(runtime.GOMAXPROCS(0), morsels)
}

// budgetFor is [ParallelGovernor.budget] for a GOMAXPROCS value the caller has
// already read. runtime.GOMAXPROCS takes the scheduler's global lock, so a walk
// that re-reads its budget at every check reads GOMAXPROCS once, before it starts.
func (g *ParallelGovernor) budgetFor(gomax, morsels int) int {
	inflight := int64(1)
	if g != nil {
		inflight = max(g.inflight.Load(), 1)
	}
	budget := gomax / int(inflight)
	if budget < 1 {
		budget = 1
	}
	if morsels > 0 && budget > morsels {
		budget = morsels
	}
	return budget
}

// Leave deregisters a parallel leaf previously registered via
// [ParallelGovernor.Enter]. It is nil-safe and idempotency is the caller's
// responsibility (call it exactly once per successful Enter).
func (g *ParallelGovernor) Leave() {
	if g != nil {
		g.inflight.Add(-1)
	}
}
