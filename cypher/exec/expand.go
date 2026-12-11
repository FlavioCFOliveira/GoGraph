package exec

// expand.go — Expand operator (task-240).
//
// Expand performs a single-hop traversal using a CSR snapshot.  For each
// input row that carries a NodeID in column inputCol, the operator expands
// the node's adjacency list and emits one row per neighbour.
//
// # Schema
//
// Output row = input row || [srcID, edgeID, dstID].
// srcID   — the originating NodeID (expr.IntegerValue).
// edgeID  — the positional index of the edge in the CSR edges array
//            (expr.IntegerValue).  This is a stable, cheap-to-compute
//            surrogate for an edge ID when a dedicated edge-ID table is
//            absent; it is consistent within a single CSR snapshot.
// dstID   — the neighbour NodeID (expr.IntegerValue).
//
// # Directions
//
// DirOut  — follows forward edges only (standard CSR adjacency).
// DirIn   — follows reverse edges; the caller must supply the reverse CSR.
// DirBoth — follows both; the operator emits forward-edge rows followed by
//            reverse-edge rows for each source node.
//
// # Edge-type filter
//
// When EdgeType is set, only edges whose positional index maps to an entry in
// EdgeTypeFilter are emitted.  The filter is a set (map[uint64]string) from
// edge position to type label; an edge passes when its type matches.  Pass a
// nil EdgeTypeFilter to disable type filtering.
//
// # Zero-alloc contract
//
// The operator reads VerticesSlice/EdgesSlice directly (no closure
// allocation).  The output Row is built by appending into a per-row
// pre-allocated slice that is reset on each Next call.
//
// # Cancellation
//
// Row mode: ctx.Err() is checked at the top of EVERY iteration of Next's loop,
// so cancellation is observed within one neighbour step.
//
// Chunk mode: fillChunk checks on entry and then whenever its per-call row
// counter is a multiple of 4096. Every caller passes maxRows <= the chunk
// capacity (4096), so in practice that is the entry check, and the latency bound
// is one chunk.
//
// This paragraph used to describe a cadence of "every 4096 emitted rows" driven
// by an emitCount field. That field was written and reset but NEVER READ, and the
// helper that incremented it carried a comment claiming it checked cancellation,
// which it did not. The code was SAFER than documented; the dead state and the
// false description are both removed (rmp #2261).

import (
	"context"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Direction controls which edges Expand follows.
type Direction uint8

const (
	// DirOut follows only out-edges of the source node.
	DirOut Direction = iota + 1
	// DirIn follows only in-edges (reverse edges).
	DirIn
	// DirBoth follows both out-edges and in-edges.
	DirBoth
)

// CSRAdjacency is the minimal interface required from a CSR snapshot.
// csr.CSR[W] satisfies this interface for any W.
//
// It is exported so a query planner in another package can supply an
// [AdjacencySource] that resolves one at execution time (rmp #2317).
type CSRAdjacency interface {
	// VerticesSlice returns the CSR offsets array (length MaxNodeID+1).
	VerticesSlice() []uint64
	// EdgesSlice returns the flat neighbour array.
	EdgesSlice() []graph.NodeID
	// HandlesSlice returns the per-slot stable edge handles parallel to
	// EdgesSlice, or nil when the snapshot carries no handles (a
	// pre-handle snapshot). The forward and reverse
	// CSRs of the same graph carry the SAME handle for a given logical
	// edge, which is what lets the reverse traversal recover per-instance
	// edge identity across parallel edges (rmp #1634).
	HandlesSlice() []uint64
}

// Expand is a Volcano pipeline operator that, for each input row, expands
// one hop along the graph's CSR adjacency.
//
// Expand is NOT safe for concurrent use.
type Expand struct {
	input Operator
	// src yields the adjacency to expand over, resolved in Init rather than held
	// from plan-build time. See [AdjacencySource].
	src AdjacencySource
	fwd CSRAdjacency // forward adjacency for THIS Init; resolved from src
	rev CSRAdjacency // reverse adjacency for THIS Init; nil for DirOut

	ctx context.Context //nolint:containedctx // stored for per-Next ctx check

	// admit is the slot-aligned relationship-type admission view for THIS Init,
	// resolved from src together with the adjacency it is keyed to. nil = no type
	// filtering was resolved. See [RelTypeAdmit] (rmp #2251); it replaced a
	// map[uint64]string probed once per CSR slot in each direction.
	admit        RelTypeAdmit
	multiplicity func(srcID, dstID uint64) int64 // per-edge CREATE multiplicity; nil = single-row emit

	edgeType string // optional edge-type filter; empty = no filter

	relCols []int // input-row columns holding existing edge IDs; nil = no check
	// intoCol, when >= 0, is the input-row column holding an ALREADY-BOUND
	// destination NodeID that this hop must land on — the openCypher
	// "expand into" case, which arises whenever a pattern closes a cycle
	// (`MATCH (a)-[:K]->(b)-[:K]->(a)`) or re-uses a bound endpoint (#2206).
	//
	// The IR translator already detects this: matchExpandStepBoundWithFrom sets
	// destRebinding and expands into a synthetic `__anon_N_to_<var>`, with an
	// equality Selection above. Without intoCol the operator therefore emits one
	// row per NEIGHBOUR of the source — building and boxing a (srcID, edgeID,
	// dstID) triplet for each — and the Selection above discards all but the one
	// that landed on the bound node. On a triangle query that is the whole
	// adjacency materialised and thrown away per input row.
	//
	// Filtering here instead costs one integer comparison per edge and emits only
	// the matches. It deliberately reuses the existing emit gate rather than
	// adding an operator, so cyphermorphism, the multiplicity queue, direction
	// handling, the edge-type filter and tombstone skipping all keep behaving
	// exactly as they do without it.
	//
	// -1 disables the filter, which is the default and the behaviour of every
	// hop whose destination is not already bound.
	intoCol int
	// intoSeek turns the expand-into FILTER above into a SEEK (rmp #2149,
	// docs/design-expand-into-symmetric-swap.md §3). The filter alone still walks
	// every slot of the source's run and pays, per slot, the edge-type filter's
	// map lookup ([Expand.passesFilter]) and the cyphermorphism check
	// ([Expand.passesRelMorphism]) — measured at 18.6% and 16.7% of a degree-64
	// closing query, against 0.98% for the destination comparison itself. Since
	// rmp #2141 the run is ordered by the total key (destination, handle), so
	// [Expand.seekIntoRuns] narrows the CURSOR to the bound destination's
	// contiguous run in O(log d + r) and those per-slot costs are paid only on
	// slots that can emit.
	//
	// The seek is ORDER-PRESERVING, not merely multiset-preserving: the slots
	// sharing a destination are contiguous and handle-ordered, so the block
	// [dstRun] returns is exactly the subsequence enumerate-and-filter would have
	// emitted, walked in the same ascending position order. Nothing above can
	// observe a difference, which is why no order-safety predicate applies here
	// (design §4).
	//
	// True by default whenever intoCol >= 0; [Expand.WithExpandIntoSeek] turns it
	// off so a differential test can compare seek against filter-only, and as an
	// operational escape hatch.
	intoSeek   bool
	fwdVerts   []uint64       // snapshot of fwd.VerticesSlice()
	fwdEdges   []graph.NodeID // snapshot of fwd.EdgesSlice()
	fwdHandles []uint64       // snapshot of fwd.HandlesSlice() (nil unless multigraph)
	revVerts   []uint64       // snapshot of rev.VerticesSlice() (nil for DirOut)
	revEdges   []graph.NodeID // snapshot of rev.EdgesSlice() (nil for DirOut)
	revHandles []uint64       // snapshot of rev.HandlesSlice() (nil for DirOut / pre-handle)
	inputRow   Row            // current input row (borrowed reference)
	// Pending state for emitting an edge N times when its
	// CREATE-multiplicity is greater than 1 (Merge5 [21]). The full row
	// is cached and re-emitted; pendingRemaining counts the extra
	// emissions left after the first one.
	pendingRow Row
	outBuf     []expr.Value // reusable output row backing slice

	// Columnar (ChunkProducer) state — used only on the FillChunk path, driven
	// through the [columnarExpand] wrapper. Zero in row mode, so the row-mode
	// Next path pays for none of it. See [Expand.fillChunk].
	chunkChild ChunkProducer // child presented column-major (nil in row mode)
	cScratch   *Chunk        // current child batch (owned, reused across FillChunk)

	inputCol int // column in the input row that carries the source NodeID
	// current expansion state
	srcID int64 // current source NodeID
	// expansion cursors
	fwdStart, fwdEnd uint64
	revStart, revEnd uint64
	pendingRemaining int64

	// slotsRead accumulates the adjacency slots this operator has CONSUMED from
	// its cursors, over every source it has finished with and every Init it has
	// been restarted by. The slots of the source currently under the cursor are
	// NOT in here: [Expand.storageAccesses] adds that open window when it is read,
	// so a run stopped early by a LIMIT still reports the slots it walked.
	slotsRead int64
	// fwdBase/revBase are the cursor positions the CURRENT source's walk started
	// from. [Expand.loadAdjacency] records them AFTER [Expand.seekIntoRuns] has
	// narrowed the range, so an expand-into seek is not charged for the block it
	// skipped rather than read.
	fwdBase, revBase uint64
	// slotsRejected counts the adjacency slots this operator consumed and then
	// DISCARDED, over its whole lifetime (rmp #2764). It is the complement of the
	// slots that reached an emission, so it and [Expand.storageAccesses] compose
	// exactly — see [Expand.rowsRemovedByFilter] for the identity and how it was
	// proved. Bumped only on branches the operator already takes to reject a slot;
	// nothing is added on the path that emits. Like slotsRead it survives re-Init.
	//
	// It is charged in the four CALLERS of [Expand.advanceFwdEdge] and
	// [Expand.advanceRevEdge] rather than inside them, which is a measured decision
	// and not a stylistic one: those two functions are the innermost code of every
	// expansion, and adding ANY statement to them costs a few percent on a
	// single-hop unfiltered walk even when the statement never executes. Measured —
	// a dead counter of exactly this shape, added to the unchanged operator, cost
	// +3.11% (p=0.003) on BenchmarkExpandDir_InVsOut_Baseline/OUT_deg1_sources, a
	// benchmark with no type filter and no morphism in which no rejection branch is
	// ever taken. Charging in the callers leaves both functions byte-identical to
	// their pre-#2764 form and halves that cost.
	slotsRejected int64

	// Columnar fan-out cursor and multiplicity re-emit state (FillChunk path).
	cScratchLen    int   // rows currently held in cScratch
	cRow           int   // index of the current input row within cScratch (outer cursor)
	cPendSrc       int64 // cached (src,edge,dst) triplet re-emitted for CREATE multiplicity
	cPendEdge      int64
	cPendDst       int64
	cPendRemaining int64 // extra chunk re-emissions of the cached triplet still owed

	dir       Direction
	fwdDone   bool // true after all forward edges for current src are exhausted
	chunkMode bool // true while the FillChunk (columnar) path drives the operator
	cScanDone bool // true once the child ChunkProducer is exhausted (a 0-row pull)

	// ─────────────────────────────────────────────────────────────────────────
	// APPENDED AT THE END DELIBERATELY (rmp #2629)
	//
	// These two are the far-endpoint gate, and they sit here rather than beside
	// the other filter state because adding an 8-byte field EARLIER in this
	// struct shifts every field after it, and the reverse-cursor state is
	// cache-line sensitive: placing dstAdmit next to `multiplicity` measured
	// +6.74% median (n=14 per arm, two interleaved binaries) on
	// BenchmarkExpandDir_InVsOut_Baseline/IN_deg1_sources — a benchmark carrying
	// no gate at all — of which only about +1.65% was the branch itself. Appending
	// instead leaves every existing offset unchanged.
	//
	// Do not move them, and do not insert a field above them, without re-running
	// that benchmark as a two-binary interleaved A/B.
	// ─────────────────────────────────────────────────────────────────────────

	// dstAdmit is the FAR-ENDPOINT predicate the planner pushed into this
	// traversal, tested per adjacency slot before the slot becomes a row. nil —
	// the default and the shape of every hop whose destination carries no
	// predicate — admits every destination. See [DstAdmit] and
	// [Expand.WithDstAdmit].
	dstAdmit DstAdmit
	// dstGated is the one-word screen the row-mode emit branch tests before it
	// consults either destination gate: true iff this hop carries an expand-into
	// column or a pushed far-endpoint predicate. Derived state, never configured
	// directly — see [Expand.refreshDstGated].
	dstGated bool
	// emitStoredDir is [ExpandConfig.EmitStoredDir]. It is appended here for
	// the same reason the two fields above are, and it costs no bytes at all:
	// it shares the word dstGated already occupies, so every existing field
	// offset is unchanged.
	emitStoredDir bool
	// cPendInv is the cached columnar triplet's stored orientation, replayed by
	// the CREATE-multiplicity path. It lives down here beside emitStoredDir,
	// not beside the cPend* fields it belongs with, for the reason the block
	// above gives: placed there it pushed the four bools that follow
	// cPendRemaining one byte along. That moved no field across a cache-line
	// boundary and left unsafe.Sizeof(Expand{}) at 576 either way, but the
	// measured sensitivity of this struct's layout makes a free zero-shift
	// placement the right one. Here both bools land in the word dstGated
	// already occupies and EVERY existing offset is byte-identical to HEAD's
	// (verified: dstAdmit 560, dir 552, slotsRejected 496, size 576).
	cPendInv bool
	// edgeUnread is [ExpandConfig.EdgeIDUnread] (rmp #3334). It lands in the
	// free byte after cPendInv, in the word dstGated already occupies, so no
	// existing offset moves.
	edgeUnread bool

	// live is the per-source forward-run state (rmp #2883), allocated on the first
	// Init that serves live runs and kept across re-Inits so its buffers are
	// reused. ONE pointer, appended last for the reason the block above gives: it
	// leaves every existing field offset unchanged and grows the struct by eight
	// bytes. nil, or a nil live.src, means this Init reads a whole-graph adjacency.
	live *expandLive

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row

	// ─────────────────────────────────────────────────────────────────────────
	// Typed traversal and per-row boxing (rmp #3332, #3334), APPENDED for the
	// reason the block above gives: no existing offset moves.
	// ─────────────────────────────────────────────────────────────────────────

	// fwdSel and revSel are the current source's TYPED SELECTIONS: the run
	// offsets, relative to fwdSelBase / revSelBase, of the arcs whose type the
	// pattern accepts, in the order the full scan visits them (rmp #3332). nil
	// means the cursor walks positions directly, which is the shape of every
	// untyped hop and of every source the type index does not serve. When
	// non-nil, fwdStart/fwdEnd (revStart/revEnd) index the selection.
	fwdSel     []uint32
	revSel     []uint32
	fwdSelBase uint64
	revSelBase uint64
	// srcVal is the current source id, boxed on the input row's first emission
	// and nil until then (rmp #3334), so a source with d emitted arcs boxes its id
	// once instead of d times, and a source with none boxes nothing.
	srcVal expr.Value
	// typed is the type-index state, nil unless [Expand.WithRelTypeIndexSource]
	// configured a source.
	typed *expandTyped

	// ─────────────────────────────────────────────────────────────────────────
	// Row-mode per-row costs (rmp #3347), APPENDED for the reason the blocks
	// above give: no existing offset moves.
	// ─────────────────────────────────────────────────────────────────────────

	// box batch-boxes the source, relationship and destination ids the row path
	// emits, so a run of emitted rows costs one cell-array allocation per
	// idBoxMaxBatch ids instead of one per boxed id ([idBoxer], rmp #2211). The
	// values are bit-for-bit the plain conversion's. It persists across re-Init,
	// so an Expand driven once per outer row under Apply keeps filling its batch.
	box idBoxer
	// relIDs holds the current input row's cyphermorphism cells as raw ids when
	// every one of them is an [expr.IntegerValue], so the per-slot check is a
	// loop over int64s instead of a type switch per sibling column. relIDsState
	// says whether relIDs describes the current input row; see
	// [Expand.passesRelMorphism].
	relIDs      []int64
	relIDsState uint8
	// intoSeeks and intoSeeksRev count this operator's forward and reverse
	// expand-into seeks since its last Close, which adds them to the
	// process-wide [ExpandIntoSeekCount] and [ExpandIntoSeekReverseCount]
	// ([Expand.flushIntoSeeks]). A seek runs once per input row, so counting it
	// in the shared atomics directly was a write to one cache line per row from
	// every concurrent query. uint16 keeps both in the padding after
	// relIDsState, so Sizeof(Expand) stays 760 (see
	// TestExpandLayoutUnchangedByStoredDir); a counter that wraps adds 1<<16 to
	// its atomic at once.
	intoSeeks    uint16
	intoSeeksRev uint16
}

// relIDsState values: the current input row's cyphermorphism cells are not
// decoded yet, are decoded into relIDs, or hold a value other than a bare id, in
// which case every slot takes the boxed check [relColHolds].
const (
	relIDsUnset uint8 = iota
	relIDsInts
	relIDsBoxed
)

// expandTyped is an [Expand]'s type-index state (rmp #3332).
type expandTyped struct {
	src RelTypeIndexSource
	// idx serves THIS Init, or nil when it scans every slot.
	idx *RelTypeIndex
	// accept is the pattern's accepted codes for THIS Init, ascending.
	accept []uint32
	// The last resolution, so a re-Init over the same pair and column (once per
	// outer row under Apply) asks the shared source nothing.
	lastFwdVerts               *uint64
	lastFwdEdges, lastRevEdges *graph.NodeID
	lastFwdLen, lastRevLen     int
	lastCol                    *RelTypeColumn
	lastIdx                    *RelTypeIndex
	lastValid                  bool
	// Merge buffers for a multi-type selection, one pair per direction because an
	// undirected hop holds both selections at once.
	fwdBuf, fwdTmp, revBuf, revTmp []uint32
}

// typedMinRun is the run length at and below which a source is scanned slot by
// slot even when a type index serves the hop: two binary searches over a run
// this short cost about what reading it does.
const typedMinRun = 8

// ExpandConfig carries the optional configuration for [NewExpand].
//
// The relationship-type FILTER is deliberately not here: it is keyed to the
// absolute edge positions of one particular adjacency, so it is supplied by the
// [AdjacencySource] that yields that adjacency and cannot drift from it
// (rmp #2317). It used to be a field, resolved at plan-build time alongside a
// pair that is now resolved at execution time — two lifetimes for two halves of
// one answer.
type ExpandConfig struct {
	// MultiplicityFn returns the Cypher CREATE-call multiplicity recorded
	// for the directed edge (srcID, dstID). When the returned count is N >
	// 1, the operator emits the corresponding output row N times in a row,
	// reflecting the openCypher rule that `MATCH ()-[r]->()` enumerates
	// each CREATE call separately even when storage holds fewer entries
	// than CREATE calls (Merge5 [21]). A nil fn (or
	// returning 0 / 1) disables the multiplicity emit and behaves like a
	// plain single-row Expand.
	MultiplicityFn func(srcID, dstID uint64) int64
	// EdgeType, when non-empty, restricts emitted edges to those whose
	// positional index is present in the [AdjacencySource]'s filter with this
	// type label.
	EdgeType string
	// RelCols lists the input-row columns holding edge IDs already traversed
	// by sibling Expand operators in the same MATCH pattern, or the flat path
	// list of a sibling [VarLengthExpand] (rmp #2904). Each emitted edge must
	// NOT match any of these columns, nor any edge of such a list (openCypher 9
	// §3.2.2 relationship-isomorphism / cyphermorphism; see [relColHolds]).
	// Empty disables the check.
	RelCols []int
	// InputCol is the column index in each input row that holds the source
	// NodeID (as expr.IntegerValue).  Defaults to 0.
	InputCol int
	// Direction to follow. Defaults to DirOut when zero.
	Direction Direction
	// EmitStoredDir appends a FOURTH column to every emitted row carrying the
	// edge's STORED orientation relative to the emitted traversal orientation:
	// false for a row the FORWARD pass produced (stored src -> dst) and true
	// for one the REVERSE pass produced (stored dst -> src).
	//
	// It is meaningful only for [DirBoth], the one direction under which the
	// orientation varies row by row; a DirOut or DirIn hop's orientation is a
	// property of the hop, which its consumer reads from the plan (rmp #2864).
	//
	// Positive polarity: off by default, so every existing caller's row width
	// and chunk schema are unchanged. The caller that sets it owns registering
	// the fourth schema column, or the row and schemaWidth disagree.
	//
	// The cell is an [expr.BoolValue] and not an integer marker because the
	// consumer reads it through a TYPE ASSERTION: a coordinate that has gone
	// stale across a projection then lands on a non-Bool and falls back,
	// instead of reading a node id as a direction.
	EmitStoredDir bool
	// EdgeIDUnread declares that nothing above this hop reads its relationship
	// column — no expression, no cyphermorphism check, no path — so the operator
	// may emit [expr.Null] there instead of boxing the edge id on every row
	// (rmp #3334). The planner sets it only when it has proved the column unread;
	// the columnar path, which boxes nothing, ignores it.
	EdgeIDUnread bool
}

// AdjacencySource yields the adjacency a traversal expands over, RESOLVED AT THE
// MOMENT IT IS CALLED rather than when the plan was built (rmp #2317).
//
// # Why a source and not a pair
//
// A relationship traversal used to receive two prebuilt CSRs, materialised while
// the operator tree was being assembled — before any row executed. That froze the
// topology to an instant chosen before the statement began, and it is why a later
// clause of a statement could not observe an earlier edge CREATE or edge DELETE
// while it observed every node write: the node side reads live stores, the edge
// side read a frozen array.
//
// Both reference engines resolve relationships at execution time against the
// transaction's own view — Memgraph's Expand::ExpandCursor::InitEdges goes through
// vertex.OutEdges with a storage::View, and Neo4j's query context resolves
// relationships per row rather than from a plan-time structure.
//
// The type filter is part of the source, not a separate config field, because it
// is KEYED to the adjacency it was built against. Resolving one without the other
// would apply a filter built for one topology to a different one.
//
// It is called from [Expand.Init], which runs once per outer row under Apply, so
// the traversal follows the writes its own statement has made.
type AdjacencySource func() (fwd, rev CSRAdjacency, admit RelTypeAdmit)

// DstAdmit reports whether an expansion's DESTINATION node satisfies a predicate
// the planner pushed INTO the traversal, so a slot that cannot survive the
// predicate never becomes a row at all (rmp #2629).
//
// # What it is for
//
// It is the far-endpoint counterpart of [RelTypeAdmit]: the relationship type is
// already decided per slot inside the walk, and this closes the same gap on the
// node the slot lands on. The motivating shape is an endpoint label —
// `MATCH (:A)-[:T]->(:B)` — whose predicate the IR translator emits as a
// Selection ABOVE the Expand, so every matched slot was built into a row, handed
// across an operator boundary, and only then tested.
//
// # The contract the supplier must honour
//
// The function is called with the raw destination [graph.NodeID] of a slot that
// has ALREADY passed the direction, type-filter, tombstone and cyphermorphism
// gates. It MUST be a pure predicate on that id — no side effects, no dependence
// on emission order or on how many times it has been called — because the gate
// runs on both the row and the columnar path and the two visit slots in different
// batch boundaries.
//
// It MUST also decide the id exactly as the predicate it replaces would have
// decided the row built from that id. Nothing in this operator can check that, so
// the caller owns it: the cypher planner supplies a closure over the SAME
// accessor the Selection's predicate would have called, which is what makes the
// two answer-identical by construction rather than by review.
//
// A nil DstAdmit admits every destination.
type DstAdmit func(dst graph.NodeID) bool

// IntersectAdjacencySource is [AdjacencySource] for the fused cyclic expand, which
// filters TWO legs and therefore needs two type filters keyed to the one adjacency
// it resolves.
type IntersectAdjacencySource func() (fwd, rev CSRAdjacency, midAdmit, endAdmit RelTypeAdmit)

// StaticIntersectAdjacency is [StaticAdjacency] for an [IntersectAdjacencySource],
// and carries the same warning: a production plan must not use it.
func StaticIntersectAdjacency(fwd, rev CSRAdjacency, midFilter, endFilter map[uint64]string) IntersectAdjacencySource {
	return func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit, RelTypeAdmit) {
		return fwd, rev,
			relTypeAdmitFromPositions(fwd, rev, midFilter),
			relTypeAdmitFromPositions(fwd, rev, endFilter)
	}
}

// StaticAdjacency is an [AdjacencySource] over a fixed pair, for callers that
// genuinely hold one — an offline traversal, or a test that builds its own CSR.
// A production query plan must NOT use it: the pair it closes over is exactly the
// plan-build materialisation this type exists to remove.
func StaticAdjacency(fwd, rev CSRAdjacency, edgeTypeFilter map[uint64]string) AdjacencySource {
	return func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) {
		return fwd, rev, relTypeAdmitFromPositions(fwd, rev, edgeTypeFilter)
	}
}

// NewExpand creates an Expand operator.
//
// src yields the forward and reverse adjacency (the reverse is required for
// DirIn/DirBoth and ignored for DirOut) together with the type filter keyed to
// them. It is consulted in [Expand.Init], not here.
func NewExpand(input Operator, src AdjacencySource, cfg ExpandConfig) *Expand {
	dir := cfg.Direction
	if dir == 0 {
		dir = DirOut
	}
	return &Expand{
		input:         input,
		src:           src,
		dir:           dir,
		edgeType:      cfg.EdgeType,
		inputCol:      cfg.InputCol,
		relCols:       cfg.RelCols,
		multiplicity:  cfg.MultiplicityFn,
		emitStoredDir: cfg.EmitStoredDir,
		edgeUnread:    cfg.EdgeIDUnread,
		// Expand-into is off unless the planner opts in via WithExpandInto (#2206).
		intoCol: -1,
		// The seek is on by default, so opting into expand-into gets the O(log d)
		// access path unless a caller explicitly asks for filter-only (#2149).
		intoSeek: true,
	}
}

// Init initialises the operator and its child.
func (op *Expand) Init(ctx context.Context) error {
	op.ctx = ctx
	// RESOLVE THE ADJACENCY NOW, not when the plan was built (rmp #2317). Init runs
	// once per outer row under Apply, so a traversal in a later clause of a
	// statement sees the edges its own earlier clauses created or deleted.
	op.fwd, op.rev, op.admit = op.src()
	op.beginLive()
	op.fwdVerts = op.fwd.VerticesSlice()
	op.fwdEdges = op.fwd.EdgesSlice()
	op.fwdHandles = op.fwd.HandlesSlice()
	if op.dir != DirOut && op.rev != nil {
		op.revVerts = op.rev.VerticesSlice()
		op.revEdges = op.rev.EdgesSlice()
		op.revHandles = op.rev.HandlesSlice()
	}
	op.fwdSel, op.revSel = nil, nil
	op.resolveTypeIndex()
	op.srcID = -1
	op.fwdDone = true
	// RESET THE REVERSE CURSOR AND THE PENDING QUEUE TOO — Init means START OVER,
	// and Init runs once per OUTER ROW under a correlated Apply, so anything a
	// previous run left behind is republished into the next one.
	//
	// The forward cursor is neutralised by fwdDone above. Neither of these two was
	// neutralised by anything: [Expand.advanceRevEdge] gates on revStart < revEnd
	// alone, and [Expand.Next] emits from the pending queue and consults the reverse
	// cursor BEFORE it pulls its first input row. A run that inherited either one
	// emitted the PREVIOUS source's rows and attributed them to the next source,
	// with op.srcID still -1 and op.inputRow still the previous run's.
	//
	// A residue is the NORMAL case, not an exotic one: an EXISTS / SemiApply stops
	// at the first match and a LIMIT at the n-th, so any run not drained to
	// exhaustion leaves one. Measured at commit 35990293 on four nodes and two arcs
	// both into b: `MATCH (a:P) WHERE EXISTS { MATCH (a)<-[r]-(x) RETURN x }
	// RETURN a.id` returned b AND c, where c has no incoming arc at all.
	//
	// The TYPED form of that query was accidentally CORRECT, which is why this
	// survived: the reverse type test recovered each slot's forward position from
	// (dst, src), was handed uint64(op.srcID) — 2^64-1 — as src, could never find a
	// counterpart for it, and rejected the slot. Answering the reverse slot from the
	// type column instead (rmp #2251) removed the accident along with the cost.
	//
	// Pinned by TestExpand_ReInitResetsReverseCursor and
	// TestExpand_ReInitResetsMultiplicityQueue here, and at engine level by
	// TestExpandReInit_ExistsReverseDoesNotLeakPriorSource; all three fail against
	// the operator as it stood at 35990293.
	//
	// CLOSE THE SLOT WINDOW FIRST. Init is the other place a cursor moves without
	// having been walked, so the slots consumed under the previous source must be
	// banked before the reset erases the evidence — the convention
	// [VarLengthExpand.Init] already follows for its own lifetime counter
	// (rmp #2761). op.slotsRead is deliberately NOT reset: an operator driven once
	// per outer row under Apply reports its WHOLE lifetime, not its last row.
	op.closeSlotWindow()
	op.revStart, op.revEnd = 0, 0
	op.revBase = 0
	op.pendingRemaining, op.pendingRow = 0, nil
	op.inputRow = nil
	op.relIDsState = relIDsUnset
	// Derived from the two destination gates, so a caller that configured either
	// one after construction cannot leave the screen stale.
	op.refreshDstGated()
	// Reset the columnar fan-out cursor so a re-Init (pooled/re-run operator)
	// re-pulls from the start. cRow = -1 makes the first advanceInputChunk step
	// to row 0 (or trigger the first child batch pull). These are inert on the
	// row-mode Next path.
	op.cRow = -1
	op.cScratchLen = 0
	op.cScanDone = false
	op.cPendRemaining = 0
	if op.cScratch != nil {
		op.cScratch.Reset()
	}
	return op.input.Init(ctx)
}

// Next emits the next (srcID, edgeID, dstID) triplet appended to the current
// input row.  It pulls a new input row whenever the current source's
// adjacency is exhausted.
//
// complexity driven by direction×filter state machine; see helpers below
func (op *Expand) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}
		if op.pendingRemaining > 0 {
			need := len(op.pendingRow)
			if cap(op.outBuf) < need {
				op.outBuf = make([]expr.Value, need)
			}
			op.outBuf = op.outBuf[:need]
			copy(op.outBuf, op.pendingRow)
			*out = op.outBuf
			op.pendingRemaining--
			return true, nil
		}
		// tryFwdEdge returns (true, true) = emitted; (false, true) = skipped
		// (filtered/morphism), retry; (_, false) = no more forward edges.
		if emitted, ok := op.tryFwdEdge(out); ok {
			if emitted {
				op.maybeQueueMultiplicity(*out)
				return true, nil
			}
			continue // skip (filtered or morphism-rejected), try next edge
		}
		// tryRevEdge follows the same convention.
		if emitted, ok := op.tryRevEdge(out); ok {
			if emitted {
				op.maybeQueueMultiplicity(*out)
				return true, nil
			}
			continue // skip reverse edge
		}
		done, err := op.advanceInput()
		if err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
	}
}

// maybeQueueMultiplicity inspects the just-emitted row's (srcID, dstID)
// pair against the configured MultiplicityFn and, when the recorded
// CREATE count is greater than 1, stages the remaining copies for
// repeated emission via the pending-row slot. The cached row is a
// fresh copy of the buffer so subsequent buildRow calls (which reuse
// outBuf) do not corrupt the queued data.
func (op *Expand) maybeQueueMultiplicity(emitted Row) {
	if op.multiplicity == nil {
		return
	}
	// The nil check comes FIRST, and that ordering is measured, not stylistic:
	// this function runs once per emitted row and the overwhelming majority of
	// hops carry no multiplicity fn at all. Computing the width before the
	// early-out cost +3.54%/+6.98% on BenchmarkExpandDir_InVsOut_Baseline,
	// which records no multiplicity and never reaches the body below.
	w := op.tripletWidth()
	if len(emitted) < w {
		return
	}
	// The appended columns are the LAST w, and w is 4 when a stored-direction
	// cell trails the triplet — so the endpoints are read from the triplet's
	// BASE rather than backwards from the end of the row, which would pick up
	// the direction cell as the destination.
	base := len(emitted) - w
	srcVal, dstVal := uint64(0), uint64(0)
	if iv, ok := emitted[base].(expr.IntegerValue); ok {
		srcVal = uint64(iv)
	}
	if iv, ok := emitted[base+2].(expr.IntegerValue); ok {
		dstVal = uint64(iv)
	}
	mult := op.multiplicity(srcVal, dstVal)
	if mult <= 1 {
		return
	}
	cp := make(Row, len(emitted))
	copy(cp, emitted)
	op.pendingRow = cp
	op.pendingRemaining = mult - 1
}

// edgeStatus is the outcome of advancing the forward or reverse edge cursor by
// one step. It is the mode-agnostic result the row-mode ([Expand.tryFwdEdge]/
// [Expand.tryRevEdge]) and columnar ([Expand.fillOneChunkRow]) emit paths share,
// so the direction/filter/morphism/multigraph decision has exactly ONE
// implementation.
type edgeStatus uint8

const (
	edgeNone edgeStatus = iota // no edge available in this direction; move on
	edgeSkip                   // an edge was consumed but filtered/morphism-rejected; retry
	edgeEmit                   // an edge is ready to emit; the returned triplet is valid
)

// tryFwdEdge attempts to emit one forward edge for the current source node.
// Returns (true, true) when a row was written, (false, true) when the forward
// cursor needs to skip a filtered edge (caller retries), (_, false) when no
// forward edge is available and the caller should check reverse edges.
func (op *Expand) tryFwdEdge(out *Row) (emitted, handled bool) {
	_, edge, dst, st := op.advanceFwdEdge()
	switch st {
	case edgeNone:
		return false, false
	case edgeSkip:
		op.slotsRejected++
		return false, true
	default: // edgeEmit
		if op.dstGated && !op.dstEmittable(dst) {
			op.slotsRejected++
			return false, true // a destination gate refused this slot — skip
		}
		if op.srcVal == nil {
			op.srcVal = op.box.box(op.srcID)
		}
		// The two builders are dispatched HERE rather than behind one helper:
		// a wrapper is itself too large to inline, so it would turn what the
		// compiler inlines today into a real call per emitted row — which is
		// the cost [Expand.buildRow] documents.
		if op.emitStoredDir {
			op.buildRowStoredDir(out, op.edgeCell(edge), op.box.box(dst), false) // forward: stored src -> dst
		} else {
			op.buildRow(out, op.edgeCell(edge), op.box.box(dst))
		}
		return true, true
	}
}

// tryRevEdge attempts to emit one reverse edge for the current source node.
// Returns (true, true) when a row was written, (false, true) when the reverse
// cursor needs to skip a filtered edge, (_, false) when no reverse edge is
// available and the caller should pull a new input row.
func (op *Expand) tryRevEdge(out *Row) (emitted, handled bool) {
	_, edge, dst, st := op.advanceRevEdge()
	switch st {
	case edgeNone:
		return false, false
	case edgeSkip:
		op.slotsRejected++
		return false, true
	default: // edgeEmit
		if op.dstGated && !op.dstEmittable(dst) {
			op.slotsRejected++
			return false, true // a destination gate refused this slot — skip
		}
		if op.srcVal == nil {
			op.srcVal = op.box.box(op.srcID)
		}
		if op.emitStoredDir {
			op.buildRowStoredDir(out, op.edgeCell(edge), op.box.box(dst), true) // reverse: stored dst -> src
		} else {
			op.buildRow(out, op.edgeCell(edge), op.box.box(dst))
		}
		return true, true
	}
}

// dstAdmitted reports whether dst passes the far-endpoint predicate the planner
// pushed into this traversal, or true when none was pushed — which is the default
// and the shape of every hop whose destination carries no predicate.
//
// It is charged on the EMIT branch and never inside [Expand.advanceFwdEdge] or
// [Expand.advanceRevEdge]: those two are the innermost code of every expansion and
// a statement added to them costs a few percent even when it never executes (see
// [Expand.slotsRejected] for the measurement that established this).
func (op *Expand) dstAdmitted(dst int64) bool {
	if op.dstAdmit == nil {
		return true
	}
	return op.dstAdmit(graph.NodeID(dst))
}

// dstEmittable reports whether dst survives EVERY destination gate this hop
// carries. It is reached only when [Expand.dstGated] is set, so the common
// ungated hop never calls it.
func (op *Expand) dstEmittable(dst int64) bool {
	return op.dstMatchesInto(dst) && op.dstAdmitted(dst)
}

// refreshDstGated recomputes the one-word screen the row-mode emit branch tests.
//
// # Why a flag and not two checks
//
// Both destination gates are absent on the overwhelming majority of hops, and the
// emit branch is walked once per surviving adjacency slot — 79 172 times for a
// single labelled count on an 80 000-edge graph. Screening both behind one
// boolean makes the ungated path one load and one branch, which is fewer than the
// inlined [Expand.dstMatchesInto] pair it replaces. Testing them separately
// measured +1.65% on an ungated expansion; see the struct's appended-field note
// for that measurement and for why the fields' PLACEMENT mattered more than the
// branch did.
//
// It is recomputed by [Expand.Init] and by both setters, so the screen cannot
// disagree with the gates whichever order the caller configures them in.
func (op *Expand) refreshDstGated() {
	op.dstGated = op.intoCol >= 0 || op.dstAdmit != nil
}

// dstMatchesInto reports whether dst is the already-bound destination this hop must
// land on, or true when no destination is bound (intoCol < 0), which is the common case.
//
// The cell is a bare NodeID, or a node a projection boxed into it (`WITH DISTINCT a, b
// MATCH (a)<--(c)-->(b)`), which is decided on its ID — see [intoCellNodeID] for why
// that is exactly the equality Selection's verdict (rmp #3318). Any other cell — a
// NULL, a non-node value — cannot be decided here, so the filter admits the edge and
// lets the Selection above decide. That keeps the operator's result a SUPERSET of the
// correct one in every case it cannot decide, which is what makes the filter safe to
// apply before the Selection rather than instead of it (#2206).
func (op *Expand) dstMatchesInto(dst int64) bool {
	if op.intoCol < 0 || op.intoCol >= len(op.inputRow) {
		return true
	}
	cell := op.inputRow[op.intoCol]
	if want, ok := cell.(expr.IntegerValue); ok {
		return int64(want) == dst
	}
	want, ok := intoCellNodeID(cell)
	if !ok {
		return true // not a node: defer to the boxed predicate above
	}
	return want == uint64(dst)
}

// intoCellNodeID resolves an expand-into cell holding a BOXED node to that node's ID
// (rmp #3318). A bound destination reaches the hop boxed whenever a projection sits
// between its binding and the hop — `WITH DISTINCT a, b` emits [expr.NodeValue] —
// and declining it left the seek and the filter both inert, so the hop emitted one
// row per neighbour for the Selection above to discard (11 M rows for 82 k kept on
// the #3300 Q069 workload).
//
// Deciding it on the ID is exactly the Selection's verdict, not an approximation of
// it: the Selection is `bound = __anon_N_to_bound` over this cell and the hop's raw
// destination id, and [expr.NodeValue.Equal] and [expr.LazyNodeValue.Equal] compare
// a node with an [expr.IntegerValue] by ID alone — labels, properties and the
// Deleted stamp play no part.
func intoCellNodeID(v expr.Value) (uint64, bool) {
	switch n := v.(type) {
	case expr.NodeValue:
		return n.ID, true
	case *expr.LazyNodeValue:
		return n.ID(), true
	}
	return 0, false
}

// WithDstAdmit pushes a far-endpoint predicate INTO this traversal, so a slot whose
// destination fails it never becomes a row (rmp #2629). Passing nil clears it, which
// returns the operator to admitting every destination.
//
// The caller owns answer-equivalence with the predicate this replaces — see
// [DstAdmit] for the contract. A rejected slot is charged to
// [Expand.rowsRemovedByFilter] exactly as a type-filtered or morphism-rejected one
// is, so the operator's own PROFILE line accounts for the rows the removed Filter
// used to report.
//
// Returns op for chaining; call before Init.
func (op *Expand) WithDstAdmit(fn DstAdmit) *Expand {
	op.dstAdmit = fn
	op.refreshDstGated()
	return op
}

// WithExpandInto binds this hop's destination to an already-bound input column, so the
// operator emits only edges landing on that node instead of one row per neighbour
// (#2206). col < 0 disables it. Returns op for chaining; call before Init.
func (op *Expand) WithExpandInto(col int) *Expand {
	op.intoCol = col
	op.refreshDstGated()
	return op
}

// WithExpandIntoSeek enables or disables the O(log d) SEEK for an expand-into hop
// (#2149). It has no effect unless [Expand.WithExpandInto] has bound a column.
//
// Disabling it keeps the expand-into FILTER and returns the operator to walking
// the whole neighbour run, which is the pre-#2149 behaviour and the "off" arm of
// the differential test that proves the two agree row for row. Returns op for
// chaining; call before Init.
func (op *Expand) WithExpandIntoSeek(enabled bool) *Expand {
	op.intoSeek = enabled
	return op
}

// ExpandIntoSeekCount reports how many times an expand-into hop has narrowed its
// FORWARD cursor to a bound destination's run since process start. It is a
// diagnostic seam for tests that must prove the seek actually FIRED — an EXPLAIN
// line proves the plan, this proves the access path — and for operational
// observability. Process-global and monotonic; callers snapshot it before and
// after a query rather than resetting it. Each operator counts its own seeks and
// adds them here when it is closed, so a query's seeks are visible once its
// result is closed, not while it is still running.
func ExpandIntoSeekCount() uint64 { return expandIntoSeekCount.Load() }

// ExpandIntoSeekReverseCount reports the same for the REVERSE cursor, which a
// DirIn or DirBoth closing hop narrows.
//
// It is counted separately because the two are independently defeatable and a
// result comparison cannot tell them apart: dropping the reverse narrowing makes
// the operator fall back to walking the whole in-edge range, which is SLOWER but
// returns exactly the same rows in the same order. Without its own counter that
// regression is invisible to every differential test — verified by injecting it.
func ExpandIntoSeekReverseCount() uint64 { return expandIntoSeekRevCount.Load() }

// expandIntoSeekCount and expandIntoSeekRevCount back the two accessors above.
var (
	expandIntoSeekCount    atomic.Uint64
	expandIntoSeekRevCount atomic.Uint64
)

// boundIntoDst returns the already-bound destination NodeID this hop must land on
// and whether it could be resolved unboxed.
//
// It reads the CURRENT input, mode-aware: the borrowed input row in row mode, and
// the current chunk cell in columnar mode. The mode split matters — inputRow is
// never populated on the FillChunk path, so before #2149 [Expand.dstMatchesInto]
// hit its length guard there and the #2206 expand-into filter was silently INERT
// under columnar execution. Results were unaffected (the equality Selection above
// still decided) but the optimisation was absent; reading the chunk cell restores
// it and lets the seek engage on both paths.
//
// It resolves exactly the cells [Expand.dstMatchesInto] decides: a bare
// non-negative NodeID, or a boxed node decided on its ID ([intoCellNodeID],
// rmp #3318). A NULL, or any other value, yields ok=false and the caller keeps the
// full range so the Selection above stays the source of truth. Keeping the seek's
// decision boundary IDENTICAL to the filter's is what makes the narrower cursor
// provably result-identical.
func (op *Expand) boundIntoDst() (uint64, bool) {
	if op.intoCol < 0 {
		return 0, false
	}
	if op.chunkMode {
		if op.cScratch == nil || op.intoCol >= op.cScratch.NumCols() ||
			op.cRow < 0 || op.cRow >= op.cScratchLen {
			return 0, false
		}
		if op.cScratch.IsInt64Column(op.intoCol) {
			v, valid := op.cScratch.Int64(op.intoCol, op.cRow)
			if !valid || v < 0 {
				return 0, false
			}
			return uint64(v), true
		}
		cell := op.cScratch.BoxCell(op.intoCol, op.cRow)
		if iv, ok := cell.(expr.IntegerValue); ok && iv >= 0 {
			return uint64(iv), true
		}
		return intoCellNodeID(cell)
	}
	if op.intoCol >= len(op.inputRow) {
		return 0, false
	}
	cell := op.inputRow[op.intoCol]
	if iv, ok := cell.(expr.IntegerValue); ok && iv >= 0 {
		return uint64(iv), true
	}
	return intoCellNodeID(cell)
}

// seekIntoRuns narrows the cursors loaded by [Expand.loadAdjacency] from the
// source's whole neighbour run to just the bound destination's contiguous run,
// turning a Θ(d) walk into an O(log d + r) seek (#2149, design §3.2).
//
// It runs only when [Expand.intoSeekTarget] resolved a destination: with the
// seek disabled, no destination bound, or a bound cell that is not a resolvable
// NodeID, the full range stays in place, the operator's output stays a SUPERSET of
// the correct result and the equality Selection above decides, which is what
// makes this incapable of being a regression.
//
// It narrows the RAW run, never a typed selection (rmp #3347): a seeking hop is
// not handed a type selection by [Expand.loadAdjacency], because the bound
// destination's run is a handful of slots that the per-slot type test answers for
// less than the two type-block binary searches a selection costs per input row.
// The rows and their order are unchanged — the selection was the run's accepted
// slots in run order, and the type test admits exactly those.
//
// Both directions are seekable: the forward CSR's run is (destination, handle)-
// ordered unconditionally since #2141, and the reverse CSR's run is
// (source, handle)-ordered by construction — csr.BuildReverse scatters with the
// source ascending over already-handle-ordered forward runs. That reverse
// invariant is implicit, so graph/csr pins it with a permanent test; a seek here
// depends on it.
func (op *Expand) seekIntoRuns(dst uint64) {
	if op.dir != DirIn {
		op.fwdStart, op.fwdEnd = dstRun(op.fwdEdges, op.fwdStart, op.fwdEnd, dst)
		if op.fwdStart >= op.fwdEnd {
			op.fwdDone = true
		}
		op.intoSeeks++
		if op.intoSeeks == 0 {
			expandIntoSeekCount.Add(1 << 16)
		}
	}
	if op.dir != DirOut && op.revEdges != nil {
		op.revStart, op.revEnd = dstRun(op.revEdges, op.revStart, op.revEnd, dst)
		op.intoSeeksRev++
		if op.intoSeeksRev == 0 {
			expandIntoSeekRevCount.Add(1 << 16)
		}
	}
}

// flushIntoSeeks adds the seeks this operator counted since its last flush to
// the process-wide counters and resets its own. It runs on Close, so a query's
// seeks are visible to [ExpandIntoSeekCount] once its operator tree is closed,
// and an operator that never seeks never writes the shared counters.
func (op *Expand) flushIntoSeeks() {
	if op.intoSeeks != 0 {
		expandIntoSeekCount.Add(uint64(op.intoSeeks))
		op.intoSeeks = 0
	}
	if op.intoSeeksRev != 0 {
		expandIntoSeekRevCount.Add(uint64(op.intoSeeksRev))
		op.intoSeeksRev = 0
	}
}

// intoSeekTarget returns the bound destination an expand-into SEEK narrows the
// current source's cursors to, and whether the seek applies: it is enabled, a
// destination column is bound, and its cell resolves to a NodeID
// ([Expand.boundIntoDst]).
func (op *Expand) intoSeekTarget() (uint64, bool) {
	if !op.intoSeek || op.intoCol < 0 {
		return 0, false
	}
	return op.boundIntoDst()
}

// advanceFwdEdge consumes at most one forward edge from the current source's
// cursor and decides its fate WITHOUT emitting. It returns the (srcID, edgeID,
// dstID) triplet and a status: edgeEmit (triplet valid), edgeSkip (an edge was
// consumed but filtered/morphism-rejected — caller retries), or edgeNone (no
// forward edge remains). It is the single source of truth for forward-edge
// semantics shared by [Expand.tryFwdEdge] (row mode) and the columnar path.
func (op *Expand) advanceFwdEdge() (src, edge, dst int64, st edgeStatus) {
	if op.dir == DirIn || op.fwdDone {
		return 0, 0, 0, edgeNone
	}
	if op.fwdStart >= op.fwdEnd {
		op.fwdDone = true
		return 0, 0, 0, edgeNone
	}
	pos := op.fwdStart
	op.fwdStart++
	// A slot reached through a type selection is of an accepted type by
	// construction, so only a slot the cursor reaches directly is type-tested
	// (rmp #3354); see [Expand.selectFwdTyped] for why the test cannot fail there.
	if op.fwdSel != nil {
		pos = op.fwdSelBase + uint64(op.fwdSel[pos])
	} else if !op.passesFilter(pos) {
		return 0, 0, 0, edgeSkip // filtered out; caller retries
	}
	d := op.fwdEdges[pos]
	edgeID := op.emittedEdgeID(op.fwdHandles, pos)
	if !op.passesRelMorphism(edgeID) {
		return 0, 0, 0, edgeSkip // cyphermorphism: duplicate edge; caller retries
	}
	return op.srcID, edgeID, int64(d), edgeEmit
}

// emittedEdgeID is the relationship identity this operator emits for the slot at
// pos of the given handle column (rmp #2317).
//
// # It is the stable handle, not the position
//
// A position indexes ONE adjacency. Since the adjacency is now resolved per Init
// rather than once at plan-build time, a position emitted by one Init can name a
// different edge in the next — and a bound relationship must not change identity
// because its statement wrote something. The handle is minted per slot, is carried
// verbatim across the compaction that shifts positions, and csr.BuildReverse gives
// the SAME handle to both directions of one logical edge, which is what
// cyphermorphism needs.
//
// The absent-column fallback returns the position. Every adjacency built from a
// graph carries handles since rmp #2317 stage 2a, so this reaches only a CSR
// assembled directly from arrays — an offline or test shape. Such an identity is
// NOT stable across a rebuild, which is exactly why the column is mandatory
// everywhere else.
func (op *Expand) emittedEdgeID(handles []uint64, pos uint64) int64 {
	if pos < uint64(len(handles)) {
		return int64(handles[pos])
	}
	return int64(pos)
}

// advanceRevEdge consumes at most one reverse edge from the current source's
// cursor and decides its fate WITHOUT emitting, following the same three-status
// convention as [Expand.advanceFwdEdge]. It is the single source of truth for
// reverse-edge semantics — undirected self-loop dedup, the reverse edge-type
// filter, the multigraph per-instance forward-position recovery, and the
// canonical edge ID for cyphermorphism — shared by [Expand.tryRevEdge] (row
// mode) and the columnar path.
func (op *Expand) advanceRevEdge() (src, edge, dst int64, st edgeStatus) {
	if op.dir == DirOut || op.revVerts == nil {
		return 0, 0, 0, edgeNone
	}
	if op.revStart >= op.revEnd {
		return 0, 0, 0, edgeNone
	}
	pos := op.revStart
	selected := op.revSel != nil
	if selected {
		pos = op.revSelBase + uint64(op.revSel[pos])
	}
	d := op.revEdges[pos]
	op.revStart++
	// Undirected self-loop deduplication: when the pattern is undirected
	// (DirBoth) and the reverse edge being considered is a self-loop on
	// the current source node (dst == srcID), the same edge has already
	// been emitted by the forward pass. Skip it to honour the openCypher
	// rule that every matched edge appears exactly once for an undirected
	// relationship pattern. The skip is restricted to DirBoth because a
	// pure DirIn traversal does not perform the forward pass and therefore
	// must still emit reverse self-loops.
	if op.dir == DirBoth && int64(d) == op.srcID {
		return 0, 0, 0, edgeSkip // self-loop already emitted by forward pass
	}
	// Edge-type filter: locate the corresponding forward-edge position so
	// the existing fwd-position-keyed filter map applies. The reverse edge
	// (revEdges[pos] → src) corresponds to the forward edge
	// (dst → src), found by scanning dst's outgoing range in the forward
	// CSR. The scan is O(deg(dst)) per reverse edge; acceptable for typical
	// graphs where in-degree and out-degree are bounded.
	//
	// A slot reached through a type selection is of an accepted type by
	// construction and is not re-tested (rmp #3354); see [Expand.selectRevTyped].
	if !selected && op.edgeType != "" {
		if !op.reverseEdgePassesFilter(uint64(d), uint64(op.srcID), pos) {
			return 0, 0, 0, edgeSkip // filtered out; caller retries
		}
	}
	// Canonical edge ID (rmp #2317): the stable handle, which csr.BuildReverse
	// gives to BOTH directions of one logical edge, so cyphermorphism observes the
	// same id whichever way the edge was traversed. That is required by openCypher 9
	// §3.2.2: an undirected `(:Label2)--()` step following a forward hop must reject
	// the same edge matched in reverse.
	//
	// # This replaced a forward-position lookup, and the lookup is why it had to
	//
	// The id used to be the forward-CSR POSITION, which meant the reverse hop had to
	// go and FIND the corresponding forward slot — by scanning dst's outgoing range,
	// and in a multigraph by matching the handle that travelled with the reverse slot,
	// because otherwise parallel (dst → src) edges all collapsed onto the first
	// forward position and reported one merged relationship type (rmp #1634). Both
	// scans existed only to recover an identity the handle already carries, so
	// emitting the handle removes them: O(deg(dst)) per reverse edge becomes O(1).
	//
	// The absent-column fallback keeps a handle-less CSR working, with the same
	// caveat [Expand.emittedEdgeID] documents; there the reverse hop still needs the
	// forward position to produce an id the forward hop would agree with.
	var edgeID int64
	if pos < uint64(len(op.revHandles)) {
		edgeID = int64(op.revHandles[pos])
	} else if fwdPos, hasFwd := op.lookupFwdEdgePos(uint64(d), uint64(op.srcID)); hasFwd {
		edgeID = int64(fwdPos)
	} else {
		edgeID = int64(uint64(len(op.fwdEdges)) + pos)
	}
	if !op.passesRelMorphism(edgeID) {
		return 0, 0, 0, edgeSkip // cyphermorphism: duplicate edge; caller retries
	}
	return op.srcID, edgeID, int64(d), edgeEmit
}

// reverseEdgePassesFilter reports whether the reverse-CSR slot revPos — the
// traversal from src back to dst, whose forward edge is (dst → src) — is of a
// type the query's edge-type filter admits. The filter is keyed by FORWARD
// position, so the reverse slot must be mapped to its own forward slot before it
// can be tested.
//
// # It must resolve the INSTANCE, not the pair (rmp #2250)
//
// Resolving the pair by lower bound alone returns the FIRST forward slot with
// this destination, and that verdict was then applied to every parallel edge of
// the pair. With `(a)-[:T1]->(b)` and `(a)-[:T2]->(b)` both present, a reverse
// `()<-[r:T1]-()` counted BOTH slots and `()<-[r:T2]-()` counted NEITHER — a
// silent over-count on one type and a silent zero on every other, while the
// forward direction of the identical data was correct. That is the same class of
// defect [revTypeAdmitSet] was built for on the shortestPath side (#2236): a
// reverse-side type test that resolves the position first is either slow or
// permissive, and permissive is indistinguishable from correct until someone
// counts.
//
// The reverse slot carries the handle that identifies its own instance, and
// since rmp #2141/#2142 the forward run for a pair is contiguous, so the exact
// sibling is found by [matchFwdByHandle] in O(log d + r) over that run — no
// O(V+E) table, which matters because Init runs once per outer row here.
//
// The lower bound remains the fallback for a CSR carrying no handles (a
// pre-handle snapshot), where the first match stands for the instance.
func (op *Expand) reverseEdgePassesFilter(dst, src, revPos uint64) bool {
	if !op.admit.Active() {
		return true // no filter declared → accept all
	}
	// The column answers the reverse slot DIRECTLY when the pair's transpose was
	// established, which is the whole point of rmp #2251: one indexed load and one
	// bit test, with no forward-position recovery at all. `known` false is an
	// ABSENCE of information, never an admission — the recovery below then runs
	// exactly as it did before the column existed.
	if admitted, known := op.admit.Rev(revPos); known {
		return admitted
	}
	if dst+1 >= uint64(len(op.fwdVerts)) {
		return false
	}
	fStart, fEnd := op.fwdVerts[dst], op.fwdVerts[dst+1]
	if op.handlesUsable() && revPos < uint64(len(op.revHandles)) {
		if fp := matchFwdByHandle(
			op.fwdEdges, op.fwdHandles, fStart, fEnd, src, op.revHandles[revPos],
		); fp != unresolvedFwdPos {
			return op.admit.Fwd(fp)
		}
		// Unresolved: this slot carries a handle no forward sibling of the pair
		// has, which a consistent CSR pair cannot produce. Fall through to the
		// pair-level answer rather than silently dropping the edge.
	}
	fwdPos, ok := firstDstPos(op.fwdEdges, fStart, fEnd, src)
	if !ok {
		return false
	}
	return op.admit.Fwd(fwdPos)
}

// handlesUsable reports whether both handle columns are present and long enough
// to index alongside their edge columns, which is the precondition every
// by-handle disambiguation in this operator shares.
func (op *Expand) handlesUsable() bool {
	return op.fwdHandles != nil && op.revHandles != nil &&
		len(op.fwdHandles) >= len(op.fwdEdges) &&
		len(op.revHandles) >= len(op.revEdges)
}

// advanceInput pulls the next row from the child operator and loads the
// corresponding adjacency ranges.  Returns (true, nil) at end-of-stream,
// (false, err) on error, (false, nil) when a new source was loaded
// successfully.
func (op *Expand) advanceInput() (done bool, err error) {
	inputRow, ok, err := nextRow(op.input, &op.pull)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	if op.inputCol >= len(inputRow) {
		return false, nil // row too narrow; skip silently
	}
	// The source column may carry either the raw NodeID (the canonical
	// in-pipeline encoding emitted by NodeScan/Expand) or a full
	// NodeValue produced by a projection alias (e.g. `WITH a` followed
	// by `MATCH (a)-->(b)`). Accept either form so cross-clause forwarding
	// of node variables through a projection does not silently drop the
	// expansion.
	switch v := inputRow[op.inputCol].(type) {
	case expr.IntegerValue:
		op.srcID = int64(v)
	case expr.NodeValue:
		op.srcID = int64(v.ID)
	default:
		return false, nil // not a node-typed value; skip silently
	}
	op.inputRow = inputRow
	op.relIDsState = relIDsUnset
	// Boxed at most ONCE per input row (rmp #3334), on its first emission, so a
	// source that emits nothing boxes nothing; every row it emits shares the box.
	op.srcVal = nil
	op.loadAdjacency(uint64(op.srcID))
	return false, nil
}

// loadAdjacency sets the forward and reverse cursor ranges for srcID uid.
func (op *Expand) loadAdjacency(uid uint64) {
	// Bank the slots the PREVIOUS source's cursors consumed before they are moved:
	// this is the only place (with [Expand.Init]) a cursor jumps without having been
	// walked, so it is the only place the window has to be closed (rmp #2761).
	op.closeSlotWindow()
	op.fwdDone = false
	op.fwdSel, op.revSel = nil, nil
	// An expand-into hop whose destination resolves seeks the raw run instead of
	// walking a type selection (rmp #3347); see [Expand.seekIntoRuns].
	intoDst, seek := op.intoSeekTarget()
	typed := !seek && op.typed != nil && op.typed.idx != nil
	// The whole-graph case is tested FIRST so an Init over a whole-graph
	// adjacency takes exactly the pre-#2883 path. A live Init has no offsets
	// array, so it always falls through to the second case.
	switch {
	case uid+1 < uint64(len(op.fwdVerts)):
		op.fwdStart = op.fwdVerts[uid]
		op.fwdEnd = op.fwdVerts[uid+1]
		if typed && op.dir != DirIn {
			op.selectFwdTyped()
		}
	case op.live != nil && op.live.src != nil:
		op.loadLiveRun(uid)
	default:
		op.fwdStart, op.fwdEnd = 0, 0
		op.fwdDone = true
	}
	if op.dir != DirOut && op.revVerts != nil && uid+1 < uint64(len(op.revVerts)) {
		op.revStart = op.revVerts[uid]
		op.revEnd = op.revVerts[uid+1]
		if typed {
			op.selectRevTyped()
		}
	} else {
		op.revStart, op.revEnd = 0, 0
	}
	// Expand-into (#2149): narrow the cursors just loaded to the bound
	// destination's run. This is the ONE place a source's range is set — from
	// advanceInput in row mode and advanceInputChunk in columnar mode — so the seek
	// applies to both paths while every downstream behaviour (the edge-type filter,
	// cyphermorphism, CREATE-multiplicity re-emission, DirBoth ordering and its
	// self-loop dedup, the cancellation cadence) is inherited unchanged.
	if seek {
		op.seekIntoRuns(intoDst)
	}
	// Rebase AFTER the seek: a narrowed cursor starts at the bound destination's
	// run, and the block the binary search stepped over was never read.
	op.fwdBase, op.revBase = op.fwdStart, op.revStart
}

// passesRelMorphism reports whether edgeID is absent from all cyphermorphism
// columns of the current input row.  It returns true when relCols is nil
// (no enforcement) or when edgeID does not match any existing column value.
//
// The check is O(len(relCols)) with no allocations.
func (op *Expand) passesRelMorphism(edgeID int64) bool {
	if len(op.relCols) == 0 {
		return true
	}
	if op.chunkMode {
		return op.passesRelMorphismChunk(edgeID)
	}
	if op.relIDsState != relIDsInts {
		if op.relIDsState == relIDsUnset {
			op.decodeRelIDs()
		}
		if op.relIDsState != relIDsInts {
			return op.passesRelMorphismBoxed(edgeID)
		}
	}
	for _, id := range op.relIDs {
		if id == edgeID {
			return false
		}
	}
	return true
}

// decodeRelIDs decodes the current input row's cyphermorphism cells once, on the
// row's first check (rmp #3347). The cells are fixed for the life of the input
// row while a source's run is checked once per slot, so a row whose cells are all
// bare ids pays one type assertion per sibling column instead of one per slot and
// column. A column outside the row is skipped, exactly as the boxed check skips
// it; any cell other than an [expr.IntegerValue] — a path list, a bound
// relationship, a NULL — leaves the row on the boxed check, so [relColHolds]
// stays the one definition of what a cell excludes.
func (op *Expand) decodeRelIDs() {
	op.relIDs = op.relIDs[:0]
	for _, col := range op.relCols {
		if col < 0 || col >= len(op.inputRow) {
			continue
		}
		iv, ok := op.inputRow[col].(expr.IntegerValue)
		if !ok {
			op.relIDsState = relIDsBoxed
			return
		}
		op.relIDs = append(op.relIDs, int64(iv))
	}
	op.relIDsState = relIDsInts
}

// passesRelMorphismBoxed is the per-cell check of [Expand.passesRelMorphism] for
// an input row whose cells are not all bare ids.
func (op *Expand) passesRelMorphismBoxed(edgeID int64) bool {
	for _, col := range op.relCols {
		if col < 0 || col >= len(op.inputRow) {
			continue
		}
		if relColHolds(op.inputRow[col], edgeID) {
			return false
		}
	}
	return true
}

// relColHolds reports whether the cyphermorphism column value v already carries
// the relationship edgeID. A single-relationship sibling (a prior [Expand]) holds
// its edge id as an [expr.IntegerValue]. A variable-length sibling holds either
// the flat path list [VarLengthExpand] emits, [srcNode, edge0, dst0, dir0, edge1,
// …], whose edge ids sit at index 1 + [VLEHopStride]*h, or — when its variable
// was bound before the pattern (`WITH [r1, r2] AS rs MATCH (a)-[rs*]->(b)`) — a
// list of [expr.RelationshipValue]. Both carry the identity
// [Expand.emittedEdgeID] emits, and every relationship of either list is
// excluded, so a fixed hop placed AFTER a variable-length hop cannot re-use a
// relationship that hop crossed (openCypher relationship isomorphism, rmp #2904).
// A sibling BEFORE a variable-length hop is excluded by
// [VarLengthConfig.ExcludedRelCols] instead.
//
// A relationship variable bound BEFORE the MATCH (`WITH r MATCH
// (a)-[r]->(b)<-[:R]-(a)`) holds the relationship itself, an
// [expr.RelationshipValue] or [*expr.LazyRelationshipValue] whose ID is that same
// identity; it is excluded too, so a later hop — in the same path or in a later
// comma-separated one — cannot re-use it (rmp #2909). Any other value excludes
// nothing, as before.
func relColHolds(v expr.Value, edgeID int64) bool {
	switch t := v.(type) {
	case expr.IntegerValue:
		return int64(t) == edgeID
	case expr.RelationshipValue:
		return int64(t.ID) == edgeID
	case *expr.LazyRelationshipValue:
		return int64(t.ID()) == edgeID
	case expr.ListValue:
		if len(t) > 0 {
			if _, relList := t[0].(expr.RelationshipValue); relList {
				for _, item := range t {
					if rv, ok := item.(expr.RelationshipValue); ok && int64(rv.ID) == edgeID {
						return true
					}
				}
				return false
			}
		}
		for i := 1; i < len(t); i += VLEHopStride {
			if iv, ok := t[i].(expr.IntegerValue); ok && int64(iv) == edgeID {
				return true
			}
		}
	}
	return false
}

// passesFilter reports whether the edge at absolute position pos (in the
// forward edges array) satisfies the optional edge-type filter.
//
// The admission view is the slot-aligned type column keyed to THIS Init's
// adjacency, masked by the pattern's accepted types (rmp #2251), so the test is
// one indexed load and one bit test. A nil view — no filter resolved while a type
// WAS requested — rejects, exactly as an absent key in the position-keyed map it
// replaced did.
//
// This is correct for both single-type (`[r:KNOWS]`) and multi-type
// (`[r:KNOWS|HATES]`) patterns. Pre-fix the predicate compared the
// looked-up type against a single op.edgeType label, which silently
// excluded edges of every accepted type other than the first.
func (op *Expand) passesFilter(pos uint64) bool {
	if op.edgeType == "" {
		return true
	}
	return op.admit.Fwd(pos)
}

// lookupFwdEdgePos returns the forward-CSR position of the edge
// (src → dst), or (0, false) when no such edge exists.
//
// Since rmp #2317 it serves only the HANDLE-LESS fallback in the reverse emit path:
// where the adjacency carries no handle column there is no orientation-free identity,
// so the reverse hop still has to recover a forward position for cyphermorphism to
// see one id for both directions of an undirected edge.
func (op *Expand) lookupFwdEdgePos(src, dst uint64) (uint64, bool) {
	if src+1 >= uint64(len(op.fwdVerts)) {
		return 0, false
	}
	// O(log d) since rmp #2141/#2142: the run is destination-ordered, and the
	// lower bound returns the FIRST slot with this destination — the same slot
	// the prior linear scan returned for parallel edges.
	return firstDstPos(op.fwdEdges, op.fwdVerts[src], op.fwdVerts[src+1], dst)
}

// buildRow writes (inputRow... || srcID || edgeID || dstID) into out.
//
// # Its body is kept inlinable, deliberately
//
// This function runs once per emitted row and the compiler INLINES it. rmp
// #2864 first added the fourth stored-direction cell here, behind an
// `if op.emitStoredDir`, and that one extra parameter and one extra store
// pushed it past the inlining budget: `can inline (*Expand).buildRow`
// disappeared from `go build -gcflags=-m`, and a two-binary interleaved A/B on
// BenchmarkExpandDir_InVsOut_Baseline measured +3.54% (OUT) and +6.98% (IN),
// n=14, p=0.000, against a +0.11% same-binary control — on a benchmark that
// emits NO direction column at all.
//
// So the fourth cell lives in [Expand.buildRowStoredDir] instead, and this one
// keeps its shape. Do not add a parameter or a statement here without checking
// that `can inline (*Expand).buildRow` survives.
//
// Since rmp #3347 it receives the relationship and destination cells already
// boxed: boxing them through [Expand.box] inside it priced it out of inlining
// (cost 221 against the budget of 80), so the callers, which are not inlined
// themselves, box them and this keeps the stores only.
func (op *Expand) buildRow(out *Row, edgeCell, dstCell expr.Value) {
	need := len(op.inputRow) + 3
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, op.inputRow)
	op.outBuf[len(op.inputRow)] = op.srcVal
	op.outBuf[len(op.inputRow)+1] = edgeCell
	op.outBuf[len(op.inputRow)+2] = dstCell
	*out = op.outBuf
}

// edgeCell is the relationship cell of an emitted row: the boxed edge id, or
// [expr.Null] when the planner proved the column unread (rmp #3334), which
// saves the box. The ids are boxed through [Expand.box] (rmp #3347), like the
// source and destination cells.
func (op *Expand) edgeCell(edgeID int64) expr.Value {
	if op.edgeUnread {
		return expr.Null
	}
	return op.box.box(edgeID)
}

// buildRowStoredDir is [Expand.buildRow] plus the fourth stored-direction cell,
// reached only by a hop that emits one. Keeping it separate is what leaves
// buildRow inlinable for every hop that does not — see that function for the
// measurement.
func (op *Expand) buildRowStoredDir(out *Row, edgeCell, dstCell expr.Value, storedInverted bool) {
	need := len(op.inputRow) + 4
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, op.inputRow)
	op.outBuf[len(op.inputRow)] = op.srcVal
	op.outBuf[len(op.inputRow)+1] = edgeCell
	op.outBuf[len(op.inputRow)+2] = dstCell
	op.outBuf[len(op.inputRow)+3] = expr.BoolValue(storedInverted)
	*out = op.outBuf
}

// tripletWidth is how many columns this operator appends per row: the
// (src, edge, dst) triplet, plus the stored-direction cell when it emits one.
func (op *Expand) tripletWidth() int {
	if op.emitStoredDir {
		return 4
	}
	return 3
}

// closeSlotWindow banks the slots consumed since the current source's walk began
// and re-opens the window at the cursors' present positions.
//
// It is called from exactly the two places a cursor moves without having been
// walked — [Expand.loadAdjacency], which jumps to the next source's run, and
// [Expand.Init], which resets the reverse cursor to zero. Everywhere else the
// cursors only ever advance by one per slot consumed, which is what makes the
// subtraction below an exact count rather than an approximation of one.
//
// Rebasing to the CURRENT positions (rather than to zero) is what makes it
// idempotent: calling it twice in a row adds nothing the second time.
func (op *Expand) closeSlotWindow() {
	op.slotsRead += int64(op.fwdStart-op.fwdBase) + int64(op.revStart-op.revBase)
	op.fwdBase, op.revBase = op.fwdStart, op.revStart
}

// storageAccesses reports the relationship slots this expansion actually read,
// which is what a db-hits figure is for. It implements the storageAccessCounter
// marker in profile.go, so PROFILE renders this operator's cell as MEASURED.
//
// # Why the emitted row count is NOT this number
//
// Expand walks every slot of the source's adjacency run and emits only the ones
// the relationship-type filter, the cyphermorphism check and the expand-into
// comparison all admit (the edgeSkip outcome). So the rows it emits are the
// ADMITTED slots, not the read ones, and until rmp #2761 the operator carried
// StorageRecordScan and reported the former. Measured on one :Root with 99 :LIKES
// and one :KNOWS out-edge (TestProfileDbHits_TypeFilteredExpandCountsSlotsWalked):
// `-->` and `-[:KNOWS]->` walk the SAME 100 slots and emit 100 rows and 1 row, so
// the derived figure moved 100x while the storage work did not move at all
// (rmp #2720, docs/explain-profile-honesty-audit-2026-09-03.md §3 refutation 2).
//
// Neo4j 5.26.16 charges the hit regardless of the predicate's outcome:
// RecordRelationshipTraversalCursor.next() calls tracer.onRelationship() INSIDE
// the `do { ... } while (!inUse() || !selection.test(getType(), ...))` loop, so a
// record read and then rejected by the type/direction selection is still counted.
// Reporting emitted edges was therefore not a different scale from Neo4j's figure
// but an incompatible definition of it.
//
// # Why this costs a non-PROFILE run nothing
//
// The counter is maintained UNCONDITIONALLY, which departs from the property
// StorageRecordScan documents ("no counting CODE AT ALL when off"). It is admitted
// because the cost is not per slot: the cursors ALREADY advance one position per
// slot consumed, so the count is recovered from their positions in O(1) per INPUT
// ROW — two subtractions and an add in [Expand.closeSlotWindow], one for the
// forward cursor and one for the reverse — and the same again here.
// There is no per-slot increment and nothing is threaded through any accessor.
// Measured with benchstat over the expand benchmarks; the comparison is recorded
// in docs/benchmarks/.
//
// # What it counts, exactly, and what it does not
//
// It counts SLOTS CONSUMED FROM THE SOURCE'S ADJACENCY CURSOR, forward and
// reverse, whatever the slot's fate — emitted, type-filtered, morphism-rejected,
// self-loop-deduplicated, or discarded by the expand-into comparison. The open
// window is included, so a walk cut short by a LIMIT reports what it walked, and
// op.slotsRead survives re-Init, so an operator driven once per outer row under an
// Apply reports its whole lifetime.
//
// A typed hop served by a type index (rmp #3332) consumes only the slots of the
// accepted types, so those are what it counts: the slots of other types are
// never read, exactly as the slots an expand-into seek steps over are not.
//
// Three access-path reads are deliberately OUTSIDE it, all binary searches rather
// than walks:
//
//   - the type-block searches of a typed hop ([selectTyped]), which locate the
//     accepted types' slots without reading the others;
//   - [Expand.seekIntoRuns]'s dstRun, which narrows the cursor to the bound
//     destination's contiguous run. The slots it steps over are not read, so
//     charging them would report the walk the seek exists to avoid.
//   - the reverse type filter's forward-position recovery
//     ([Expand.reverseEdgePassesFilter]), which probes the DESTINATION's forward
//     run — a different node's adjacency — when the type column cannot answer the
//     reverse slot directly. Since rmp #2251 the column answers directly whenever
//     the pair's transpose was established, so this is the fallback and not the
//     path.
//
// Neither is silent: both are stated here, and both are of the same kind as the
// property reads this column does not count for any operator (see
// [StorageRecordScan]).
func (op *Expand) storageAccesses() int64 {
	return op.slotsRead + int64(op.fwdStart-op.fwdBase) + int64(op.revStart-op.revBase)
}

// rowsRemovedByFilter reports the adjacency slots this expansion consumed and then
// DISCARDED. It implements the rowsRemovedCounter marker in rows_removed.go, so
// PROFILE renders a figure for this operator rather than omitting the cell
// (rmp #2764).
//
// # Why the operator needs it even though it already reports db-hits
//
// Since rmp #2761 [Expand.storageAccesses] reports the slots the cursors WALKED
// and the wrapper reports the rows EMITTED, so a reader might try to subtract one
// from the other. That difference is not this number, for two reasons that pull in
// opposite directions: a multigraph CREATE multiplicity re-emits one admitted
// triplet several times ([Expand.maybeQueueMultiplicity]), inflating Rows above the
// admitted slots; and an expand-into SEEK narrows the cursor before the walk
// begins, so the slots it jumped over appear in neither figure. The subtraction is
// therefore an estimate; this is a count.
//
// # What it counts, exactly
//
// Every one of the four fates a consumed slot can meet other than emission, each
// counted where the operator already branches to reject it:
//
//   - the relationship-TYPE filter, forward ([Expand.passesFilter]) and reverse
//     ([Expand.reverseEdgePassesFilter]) — the fate that made refutation 2 of the
//     honesty audit invisible from the reader's side;
//   - CYPHERMORPHISM, which rejects a relationship already bound earlier in the
//     same pattern (openCypher 9 §3.2.2);
//   - the undirected SELF-LOOP deduplication, which drops a reverse self-loop the
//     forward pass has already emitted;
//   - the expand-into DESTINATION comparison ([Expand.dstMatchesInto]), which drops
//     a neighbour that is not the already-bound target.
//
// The last two are not "filters" in PostgreSQL's sense — one is a de-duplication
// and one is a join condition — and that is a DIVERGENCE this operator's figure
// makes deliberately, recorded here rather than left for a reader to infer. It is
// made because the figure's contract is "candidate rows this operator read and
// discarded", which is the question a reader of an expensive Expand is asking;
// splitting one operator's discard count into four unlabelled numbers would answer
// a question nobody asked. PostgreSQL can split (`Rows Removed by Filter` vs
// `by Join Filter` vs `by Index Recheck`) because it prints the qual beside each
// figure; GoGraph prints no expression next to an Expand.
//
// # How the exactness is established, not argued
//
// Every slot the cursors consume leaves through exactly one of two exits: a
// rejection counted here, or an emission. So
//
//	storageAccesses() == rowsRemovedByFilter() + slots that reached an emission
//
// holds at every instant at which no advance is half-finished, in BOTH the row-mode
// and columnar paths, and both sides of it are counted independently — one from the
// cursor positions, one from the reject branches. It was verified with a temporary
// probe that panicked on disagreement across the package's expand tests and the
// engine-level PROFILE tests, then removed. That is what makes the figure
// falsifiable rather than plausible: an increment placed on the wrong branch, or
// one branch left uncounted, breaks the identity.
//
// # One asymmetry between the two paths, stated rather than hidden
//
// The expand-into DESTINATION comparison exists only on the row-mode path:
// [Expand.fillOneChunkRow] emits every slot the shared advance admits and leaves
// the residual equality to the Selection above it, which is sound (the result is a
// superset the Selection then narrows) but means a columnar expand-into reports no
// rejections from that source. With the seek enabled — the default whenever a
// destination is bound — the cursor is narrowed to the destination's run before the
// walk, so the comparison rejects nothing on either path and the two agree. They
// can differ only when [Expand.WithExpandIntoSeek] has disabled the seek, which is
// a differential-test seam and not a planner choice.
//
// # Where the charge is taken, and why not one level deeper
//
// Every rejection leaves [Expand.advanceFwdEdge] or [Expand.advanceRevEdge] as the
// single status `edgeSkip`, and there are exactly FOUR callers of those two
// functions — [Expand.tryFwdEdge], [Expand.tryRevEdge] and the two arms of
// [Expand.fillOneChunkRow]. The charge is taken in all four, on the branch each
// already takes to retry, plus at the two expand-into comparisons which live in the
// callers already. So the mapping from rejection to increment stays one-to-one
// while the two advance functions keep the exact source they had before rmp #2764.
//
// That is a MEASURED decision. Those functions are the innermost code of every
// expansion, and a statement added to them costs a few percent even when it never
// runs: a dead counter of exactly this shape, added to the unchanged operator, cost
// +3.11% (p=0.003, n=8) on BenchmarkExpandDir_InVsOut_Baseline/OUT_deg1_sources —
// a benchmark with neither a type filter nor a morphism, in which no rejection
// branch is ever taken. Charging inside the advance functions measured +4.90% on
// that arm and +5.35% on its sibling; charging in the callers leaves the sibling
// unchanged and the first at +2.16%, inside the envelope the dead counter defines.
//
// # Cost
//
// One integer increment on branches the operator had already decided to take, and
// on which it does no other work; nothing at all on the path that emits. That is
// PostgreSQL's placement of the same counter (execScan.c:255, REL_17_STABLE) and
// the reason rows_removed.go admits a per-record increment where
// [storageAccessCounter] refuses one.
func (op *Expand) rowsRemovedByFilter() int64 { return op.slotsRejected }

// Close releases resources and closes the child operator.
func (op *Expand) Close() error {
	op.fwdVerts = nil
	op.fwdEdges = nil
	op.revVerts = nil
	op.revEdges = nil
	op.outBuf = nil
	op.cScratch = nil
	op.live = nil
	op.fwdSel, op.revSel = nil, nil
	op.srcVal = nil
	if op.typed != nil {
		op.typed.idx, op.typed.lastIdx, op.typed.lastCol, op.typed.lastValid = nil, nil, nil, false
	}
	op.flushIntoSeeks()
	return op.input.Close()
}

// expandLive is an [Expand]'s state for serving per-source forward runs from a
// [liveOutAdjacency] (rmp #2883).
type expandLive struct {
	// src is the live adjacency THIS Init reads from, or nil.
	src liveOutAdjacency
	// at is the instant this Init reads at, from [liveOutAdjacency.LiveBegin].
	at uint64
	// handleSeen records that this Init has read a live source whose entry
	// carries a handle column; see [liveEdgeIdentity].
	handleSeen bool
	// col is the operator's private type column: one run's codes at a time, so a
	// typed live Init tests a slot with the same [RelTypeAdmit.Fwd] the
	// whole-graph column answers.
	col RelTypeColumn
	// Reused run buffers, so a run costs no allocation once they have grown to
	// the largest out-degree this operator has served.
	dsts    []graph.NodeID
	handles []uint64
	codes   []uint32
	zeros   []uint64
}

// beginLive switches this Init to per-source forward runs when its source
// yielded a [liveOutAdjacency] and the hop reads outgoing edges only (rmp #2883).
//
// A typed hop gets an admission view over the operator's private column, which
// each run refills, so [Expand.passesFilter] is unchanged. The accepted codes are
// resolved here, at the Init instant, exactly where the whole-graph source
// resolves them.
func (op *Expand) beginLive() {
	if op.live != nil {
		op.live.src = nil
	}
	if op.dir != DirOut {
		return
	}
	la, ok := op.fwd.(liveOutAdjacency)
	if !ok {
		return
	}
	if op.live == nil {
		op.live = &expandLive{}
	}
	lv := op.live
	var accept []uint32
	lv.src = la
	lv.at, accept = la.LiveBegin()
	lv.handleSeen = false
	lv.col = RelTypeColumn{}
	if op.edgeType != "" {
		op.admit = lv.col.Admit(accept)
	} else {
		op.admit = RelTypeAdmit{}
	}
}

// loadLiveRun points the forward cursor at uid's run from the live adjacency, or,
// when the operator had to switch to a whole-graph adjacency, at uid's range in it.
func (op *Expand) loadLiveRun(uid uint64) {
	lv := op.live
	d, h, c, extra, handleCol := lv.src.LiveOutRun(
		graph.NodeID(uid), lv.at, lv.dsts[:0], lv.handles[:0], lv.codes[:0])
	lv.dsts, lv.handles, lv.codes = d, h, c
	ids, ok := liveEdgeIdentity(len(d), h, handleCol, lv.handleSeen, &lv.zeros)
	if !ok {
		op.switchToFallback()
		if uid+1 < uint64(len(op.fwdVerts)) {
			op.fwdStart, op.fwdEnd = op.fwdVerts[uid], op.fwdVerts[uid+1]
		} else {
			op.fwdStart, op.fwdEnd = 0, 0
			op.fwdDone = true
		}
		return
	}
	liveOutRunServed.Add(1)
	if handleCol {
		lv.handleSeen = true
	}
	op.fwdEdges, op.fwdHandles = d, ids
	lv.col.fwdCodes, lv.col.fwdExtra = c, extra
	op.fwdStart, op.fwdEnd = 0, uint64(len(d))
}

// switchToFallback replaces this Init's live adjacency with the whole-graph one
// at the same instant. [liveEdgeIdentity] documents why no identity emitted
// before the switch can disagree with one emitted after it.
func (op *Expand) switchToFallback() {
	liveFallbacks.Add(1)
	op.fwd, op.admit = op.live.src.LiveFallback(op.live.at)
	op.live.src = nil
	op.fwdVerts = op.fwd.VerticesSlice()
	op.fwdEdges = op.fwd.EdgesSlice()
	op.fwdHandles = op.fwd.HandlesSlice()
}

// ─────────────────────────────────────────────────────────────────────────────
// Columnar (ChunkProducer) path
// ─────────────────────────────────────────────────────────────────────────────
//
// columnarExpand presents an [Expand] as a [ChunkProducer]/[NodeIDColumnProducer]
// so a columnar-aware parent (a [ColumnarFilter] over the far-node property, or a
// columnar aggregation over the traversal output) drains it column-major, keeping
// the chunk chain unbroken across the traversal (design docs/columnar-deepening-
// design.md §4). The traversal itself is NOT vectorized — a single-hop pointer
// chase is not scan-heavy — so this removes nothing on the expansion; it is output
// plumbing that lets the O(edges) rows Expand emits flow into an unboxed filter /
// aggregation above.
//
// The output chunk is the input passthrough columns (whatever the child emitted,
// copied cell-for-cell) followed by three int64 columns srcID, edgeID, dstID. The
// dstID/srcID columns are raw NodeIDs, so a columnar predicate can read the far
// node's NodeID unboxed to fetch a property — hence [NodeIDColumnProducer].
//
// Only the planner builds it, and ONLY when the child is itself a [ChunkProducer]
// (design §6.2): a plain [Expand] over a row-mode child stays row-mode (its Next is
// the byte-identical fallback). This is why the [ChunkProducer] methods live on
// this distinct wrapper rather than on [Expand] — a plain Expand must NOT advertise
// [ChunkProducer], or a generic columnar sink would drain it with no unbroken chain
// below and no win.
//
// columnarExpand is NOT safe for concurrent use.
type columnarExpand struct {
	*Expand
}

// ChunkOperator is an [Operator] that can also be driven column-major.
//
// It is the return type of [NewColumnarExpand] rather than a bare [ChunkProducer]
// so that a recogniser which ends up with NO operator above the expansion — a
// `count(*)` whose only predicate was pushed into the traversal (rmp #2629) — can
// return the wrapper as the subtree's operator without a type assertion that
// cannot fail and therefore cannot be tested. It is the same reasoning
// [Profiler.WrapChunk] is documented with, applied in the other direction.
type ChunkOperator interface {
	Operator
	ChunkProducer
}

// NewColumnarExpand presents exp as a [ChunkProducer] when exp's child is itself a
// [ChunkProducer] (so [Expand.fillChunk] can pull it column-major and the chunk
// chain stays unbroken). It returns (wrapper, true) on success or (nil, false) when
// the child is row-mode, in which case the caller keeps the plain row-mode exp. The
// returned wrapper also implements [NodeIDColumnProducer] and, being an
// [Operator] in its own right, [ChunkOperator].
func NewColumnarExpand(exp *Expand) (ChunkOperator, bool) {
	cp, ok := exp.input.(ChunkProducer)
	if !ok {
		return nil, false
	}
	exp.chunkChild = cp
	return columnarExpand{exp}, true
}

// NewOutputChunk returns a [Chunk] whose columns mirror the child's output columns
// (the passthrough) followed by three int64 columns srcID, edgeID, dstID. It
// implements [ChunkProducer].
func (c columnarExpand) NewOutputChunk(capacity int) *Chunk { return c.columnarOutputChunk(capacity) }

// FillChunk appends up to maxRows more (passthrough || srcID, edgeID, dstID) rows
// into dst column-major and returns the number appended (0 at end-of-stream). It
// implements [ChunkProducer].
func (c columnarExpand) FillChunk(dst *Chunk, maxRows int) (int, error) {
	return c.fillChunk(dst, maxRows)
}

// nodeIDColumnProducer marks columnarExpand as a [NodeIDColumnProducer]: the
// passthrough node columns and the srcID/dstID columns carry raw int64 NodeIDs.
func (c columnarExpand) nodeIDColumnProducer() {}

// columnarOutputChunk builds the output chunk schema: the child's per-column kinds
// (the passthrough), then three int64 columns for srcID, edgeID, dstID. The
// passthrough kinds are read from a fresh child template so a scalar column stays
// unboxed; a non-scalar (boxed) child column stays boxed, byte-identically.
//
// The template is built at capacity 1 — not at capacity — because only its SCHEMA
// is read ([Chunk.NumCols] and [Chunk.ColKind], both fixed at construction) before
// it is discarded; capacity 1 gives it the minimal backing, matching
// [NewColumnarHashJoin]'s templates. It must not be 0: [NewChunk] and
// [NewDynamicChunk] map a capacity < 1 to [DefaultChunkCapacity], which would
// silently restore the full allocation. The returned chunk — the one that actually
// carries rows — keeps the caller's capacity.
func (op *Expand) columnarOutputChunk(capacity int) *Chunk {
	template := op.chunkChild.NewOutputChunk(1)
	p := template.NumCols()
	kinds := make([]expr.Kind, p+op.tripletWidth())
	for j := 0; j < p; j++ {
		kinds[j] = template.ColKind(j)
	}
	kinds[p] = expr.KindInteger   // srcID
	kinds[p+1] = expr.KindInteger // edgeID
	kinds[p+2] = expr.KindInteger // dstID
	if op.emitStoredDir {
		kinds[p+3] = expr.KindBool // storedInverted
	}
	return NewChunk(capacity, kinds...)
}

// fillChunk is the column-major counterpart of [Expand.Next]: it appends up to
// maxRows output rows into dst and returns the number appended (0 at
// end-of-stream). It preserves EXACTLY what Next guarantees — DirOut/DirIn/DirBoth,
// the edge-type filter, edge multiplicity, cyphermorphism, and multigraph
// per-instance relationship typing on reverse hops — by reusing the same
// [Expand.advanceFwdEdge]/[Expand.advanceRevEdge] decision helpers Next uses.
//
// The two-level fan-out cursor (current input-row index cRow within the child
// batch, plus the per-source edge cursors) PERSISTS across calls: filling stops
// mid-input-row when dst reaches maxRows and resumes on the next call (the DuckDB
// partially-consumed-input pattern, one level deeper than [ColumnarFilter]'s
// scratchPos). A short return (n < maxRows) therefore means the CHILD is exhausted,
// which the drain relies on for end-of-stream.
func (op *Expand) fillChunk(dst *Chunk, maxRows int) (int, error) {
	// cRow is -1 exactly from Init until the first child batch is pulled, so this
	// counts one engagement per execution without a field of its own (the Expand
	// layout is pinned by expand_layout_test.go).
	if op.cRow == -1 && !op.cScanDone {
		metrics.IncCounter(metricColumnarExpandEngage, 1)
	}
	op.chunkMode = true
	n := 0
	for n < maxRows {
		if n&4095 == 0 {
			if err := op.ctx.Err(); err != nil {
				return n, err
			}
		}
		appended, done, err := op.fillOneChunkRow(dst)
		if err != nil {
			return n, err
		}
		if done {
			return n, nil
		}
		if appended {
			n++
		}
	}
	return n, nil
}

// fillOneChunkRow advances the columnar state machine until it writes exactly one
// output row into dst (appended=true) or reaches end-of-stream (done=true). It
// mirrors the body of the [Expand.Next] outer loop, appending column-major instead
// of building a boxed [Row]: it drains pending CREATE-multiplicity re-emissions
// first, then a forward edge, then a reverse edge, and advances to the next input
// row when the current source's edges are exhausted.
func (op *Expand) fillOneChunkRow(dst *Chunk) (appended, done bool, err error) {
	for {
		if op.cPendRemaining > 0 {
			op.appendChunkRow(dst, op.cRow, op.cPendSrc, op.cPendEdge, op.cPendDst, op.cPendInv)
			op.cPendRemaining--
			return true, false, nil
		}
		if src, edge, d, st := op.advanceFwdEdge(); st != edgeNone {
			if st == edgeEmit && op.dstAdmitted(d) {
				op.appendChunkRow(dst, op.cRow, src, edge, d, false)
				op.maybeQueueMultiplicityChunk(src, edge, d, false)
				return true, false, nil
			}
			op.slotsRejected++
			continue // skipped (filtered / morphism- / endpoint-rejected)
		}
		if src, edge, d, st := op.advanceRevEdge(); st != edgeNone {
			if st == edgeEmit && op.dstAdmitted(d) {
				op.appendChunkRow(dst, op.cRow, src, edge, d, true)
				op.maybeQueueMultiplicityChunk(src, edge, d, true)
				return true, false, nil
			}
			op.slotsRejected++
			continue // skipped reverse edge
		}
		eos, aerr := op.advanceInputChunk()
		if aerr != nil {
			return false, false, aerr
		}
		if eos {
			return false, true, nil
		}
	}
}

// advanceInputChunk moves the fan-out cursor to the next usable input row,
// pulling a fresh child batch when the current one is drained, and loads that
// row's adjacency ranges. It returns eos=true at end-of-stream. Narrow rows and
// rows whose source column is not a node id are skipped, mirroring the row-mode
// [Expand.advanceInput] "skip silently" behaviour.
func (op *Expand) advanceInputChunk() (eos bool, err error) {
	for {
		op.cRow++
		if op.cRow >= op.cScratchLen {
			if op.cScanDone {
				return true, nil
			}
			if err := op.ctx.Err(); err != nil {
				return false, err
			}
			if op.cScratch == nil {
				op.cScratch = op.chunkChild.NewOutputChunk(DefaultChunkCapacity)
			} else {
				op.cScratch.Reset()
			}
			nrows, ferr := op.chunkChild.FillChunk(op.cScratch, op.cScratch.Cap())
			if ferr != nil {
				return false, ferr
			}
			op.cScratchLen = nrows
			op.cRow = 0
			if nrows == 0 {
				op.cScanDone = true
				return true, nil
			}
		}
		sid, ok := op.chunkSrcID(op.cRow)
		if !ok {
			continue // narrow / non-node / null source: skip this row
		}
		op.srcID = sid
		op.loadAdjacency(uint64(sid))
		return false, nil
	}
}

// chunkSrcID reads the source NodeID from the input column of cScratch row r,
// mirroring [Expand.advanceInput]'s acceptance of either a raw NodeID or a
// [expr.NodeValue] produced by a projection alias. A NULL, a narrow row, or a
// non-node value returns ok=false so the caller skips the row.
func (op *Expand) chunkSrcID(r int) (int64, bool) {
	if op.inputCol < 0 || op.inputCol >= op.cScratch.NumCols() {
		return 0, false
	}
	if op.cScratch.IsInt64Column(op.inputCol) {
		v, valid := op.cScratch.Int64(op.inputCol, r)
		if !valid {
			return 0, false
		}
		return v, true
	}
	switch v := op.cScratch.BoxCell(op.inputCol, r).(type) {
	case expr.IntegerValue:
		return int64(v), true
	case expr.NodeValue:
		return int64(v.ID), true
	default:
		return 0, false
	}
}

// appendChunkRow appends one output row into dst: the passthrough columns copied
// cell-for-cell (unboxed for a scalar) from cScratch row srcRow, then the three
// int64 columns srcID, edgeID, dstID. All p+3 columns advance by one, keeping dst
// rectangular.
func (op *Expand) appendChunkRow(dst *Chunk, srcRow int, src, edge, dstID int64, storedInverted bool) {
	p := op.cScratch.NumCols()
	for j := 0; j < p; j++ {
		op.cScratch.CopyCellTo(j, srcRow, dst, j)
	}
	dst.AppendInt64(p, src)
	dst.AppendInt64(p+1, edge)
	dst.AppendInt64(p+2, dstID)
	if op.emitStoredDir {
		dst.AppendBool(p+3, storedInverted)
	}
}

// The stored-direction chunk cell above is WRITE-ONLY on every shape reachable
// today, and that is measured rather than assumed (rmp #2864):
//
//   - It is REACHED. Replacing the AppendBool with a panic fired on 11 tests in
//     package cypher and on 1 TCK scenario, so chunk plans really do emit it.
//   - Its VALUE is not read. Inverting it changed no answer anywhere: all 3897
//     TCK scenarios still passed, as did package cypher and package exec.
//
// The two hold together because the shapes are disjoint. A plan that drives the
// CHUNK path is an aggregate or a filter that does not hydrate the relationship
// (count(*) and count(r) take ZERO orientation decisions, verified with the
// per-arm counters), and a plan that DOES hydrate it — sum(r.w) over the same
// undirected hop — resolves the row in row mode and reads the cell
// [Expand.buildRowStoredDir] wrote instead.
//
// It is kept, and kept correct, for two reasons. The column itself is not
// optional: a chunk whose width disagrees with the schema the planner advanced
// is a silent column shift, and removing it fails 9 TCK scenarios. And once the
// column exists, writing the true value costs exactly what writing a wrong one
// costs, while a future consumer that boxes a chunk row and hydrates the
// relationship would read it. What is NOT claimed is that any test verifies this
// value; nothing does, and that is why this note exists.

// maybeQueueMultiplicityChunk mirrors [Expand.maybeQueueMultiplicity] for the
// columnar path: when the CREATE-multiplicity recorded for (src, dst) is greater
// than one, it caches the triplet and stages the remaining copies for re-emission
// (the passthrough is re-read from the still-current cScratch row cRow, which does
// not advance while re-emissions are owed).
func (op *Expand) maybeQueueMultiplicityChunk(src, edge, dst int64, storedInverted bool) {
	if op.multiplicity == nil {
		return
	}
	mult := op.multiplicity(uint64(src), uint64(dst))
	if mult <= 1 {
		return
	}
	op.cPendSrc, op.cPendEdge, op.cPendDst = src, edge, dst
	op.cPendInv = storedInverted
	op.cPendRemaining = mult - 1
}

// passesRelMorphismChunk is the columnar counterpart of the row-mode
// cyphermorphism check in [Expand.passesRelMorphism]: it rejects edgeID when it
// already appears in any sibling relationship column of the current cScratch input
// row cRow. A sibling edge column is an int64 column (a prior Expand's edgeID); a
// non-int64 column is boxed once and inspected, byte-identically to the row path.
func (op *Expand) passesRelMorphismChunk(edgeID int64) bool {
	for _, col := range op.relCols {
		if col < 0 || col >= op.cScratch.NumCols() {
			continue
		}
		if op.cScratch.IsInt64Column(col) {
			if v, valid := op.cScratch.Int64(col, op.cRow); valid && v == edgeID {
				return false
			}
			continue
		}
		if relColHolds(op.cScratch.BoxCell(col, op.cRow), edgeID) {
			return false
		}
	}
	return true
}
