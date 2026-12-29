package exec

// shortest_path.go — ShortestPath and AllShortestPaths operators
// (task-262, doc refresh in task-393, flat-list emission in rmp #1692).
//
// ShortestPath uses BFS to find a single shortest path between a source and
// destination node. It emits one row containing the path as a flat alternating
// [expr.ListValue] (or [expr.Null] if no path exists), appended to the input
// row.
//
// AllShortestPaths uses level-synchronous BFS with a multi-predecessor map to
// find all paths of minimum length. It emits one row per shortest path found
// (or zero rows if no path exists).
//
// Both operators enforce relationship-uniqueness within each path (no edge
// repeated). BFS naturally avoids revisiting nodes, ensuring each node appears
// at most once per path in the shortest-path case.
//
// # Algorithm choice (why single-direction BFS, not bidirectional or Dijkstra)
//
// Cypher's shortestPath() / allShortestPaths() operates on the unweighted edge
// count (semantically: fewest hops), so the optimal algorithm is BFS. The
// alternatives considered were:
//
//   - Bidirectional BFS — halves the expected exploration cost when both
//     endpoints are fixed and the graph is reasonably regular, but doubles
//     implementation and test surface and confers no asymptotic improvement.
//     Forward-only BFS is kept until a measured benchmark shows the doubling
//     pays off in this codebase.
//   - Dijkstra / A* — only beneficial for weighted shortest paths or with an
//     admissible heuristic; neither applies to unweighted Cypher semantics.
//
// For the all-shortest-paths variant, the standard solution is level-
// synchronous BFS with a multi-predecessor map: at each BFS level we record
// every predecessor edge that reaches a node at the current distance; once dst
// is first found, the predecessor DAG is traversed in reverse to enumerate
// every shortest path. This is the textbook approach (see e.g. CLRS chap. 22
// and graph-DB documentation on allShortestPaths).
//
// # Input schema
//
// Each input row must carry:
//   - srcCol: the source NodeID (expr.IntegerValue or expr.NodeValue).
//   - dstCol: the destination NodeID (expr.IntegerValue or expr.NodeValue).
//
// # Output schema and per-instance relationship typing (rmp #1692)
//
// Instead of emitting an empty-typed [expr.PathValue], both operators emit the
// SAME flat alternating list encoding that [VarLengthExpand] emits, at stride
// [VLEHopStride]:
//
//	[srcNodeID, fwdPos0, dstNode0, dir0, fwdPos1, dstNode1, dir1, …]
//
// where fwdPosH is the FORWARD-CSR position of hop H's physical edge
// (handle-disambiguated via [buildRevToFwd], so a reverse hop over a multigraph
// parallel edge records the SAME forward position as the matching forward hop)
// and dirH is [VLEDirForward] or [VLEDirReverse]. The cypher-package relationship
// hydrator ([resolveHopRel], reached through the path variable's pathVarMeta
// registration) then reports each hop's OWN per-instance type and properties.
// For a zero-length path (src == dst) the list is [srcNodeID] (1 element).
//
// ShortestPath:     inputRow... || pathList (or Null when unreachable).
// AllShortestPaths: one row per shortest path: inputRow... || pathList.
//
// # Relationship-type filter
//
// Both operators accept an EdgeType gate plus an EdgeTypeFilter presence-set of
// forward edge positions (the same shape [VarLengthExpand] and [Expand] use).
// A forward expansion is gated by its absolute (forward) position; a reverse
// expansion is gated by the resolved forward position. The test is MEMBERSHIP,
// not equality, so a disjunction `[:T1|T2*]` accepts an edge of either type.
//
// # Hop bounds
//
// When the wrapped pattern carries a minimum/maximum hop bound, MinHops bounds
// the shortest acceptable length (a zero-length src==dst path is reported only
// when MinHops == 0) and MaxHops caps the search depth. openCypher restricts the
// lower bound of a shortestPath pattern to 0 or 1; the operator nonetheless
// honours any MinHops/MaxHops it is given.
//
// # Concurrency
//
// ShortestPath and AllShortestPaths are NOT safe for concurrent use.
//
// # Cancellation
//
// ctx.Err() is checked at the top of every Next call and inside BFS loops.

import (
	"context"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// shortestNoMaxHops is the maxHops of a pattern without an upper bound, the one the plan
// has too (ir.ShortestPath.MaxDepth). It is no 0, which is a bound: `[*0..0]` and `[*..0]`
// (rmp #4113).
const shortestNoMaxHops = math.MaxInt

// spPredEntry records one predecessor edge during BFS. rawPos is the position
// within the expansion's own CSR (forward CSR for a forward expansion, reverse
// CSR for a reverse expansion); fwd marks which CSR it indexes. The forward
// position used for per-instance hydration and the type filter is resolved from
// (rawPos, fwd) at reconstruction time via [resolveFwdPos].
type spPredEntry struct {
	parent uint64
	rawPos uint64
	fwd    bool
}

// aspPredEntry records one predecessor edge during all-shortest-paths BFS.
type aspPredEntry = spPredEntry // same shape; alias for clarity at use-sites

// hop is a reconstructed path hop: the destination node plus the
// handle-disambiguated forward edge position and the traversal direction.
type hop struct {
	dstID    uint64
	fwdPos   uint64
	reversed bool
}

// ─────────────────────────────────────────────────────────────────────────────
// ShortestPath
// ─────────────────────────────────────────────────────────────────────────────

// ShortestPath is a Volcano pipeline operator that, for each input row, finds
// a single shortest path from srcCol to dstCol using BFS and emits one output
// row containing the flat alternating path list (or Null if unreachable).
//
// ShortestPath is NOT safe for concurrent use.
type ShortestPath struct {
	input Operator
	// src yields the adjacency, resolved in Init rather than held from plan-build
	// time. See [AdjacencySource].
	src AdjacencySource
	fwd CSRAdjacency
	rev CSRAdjacency

	ctx context.Context //nolint:containedctx // stored for per-Next ctx check

	// admit is the slot-aligned relationship-type admission view keyed to this
	// Init's adjacency (rmp #2251). It answers a FORWARD slot by indexed load, and
	// a REVERSE slot directly — no position resolution — whenever the pair's
	// transpose could be established; see [RelTypeAdmit].
	admit RelTypeAdmit
	// pathPred, when non-nil, is a whole-path predicate that references the path
	// variable (#1786). The operator then runs an EXHAUSTIVE search returning the
	// shortest path that SATISFIES the predicate, rather than the unconstrained
	// shortest path. It is called with the candidate's full output row (the input
	// row followed by the candidate path-list column).
	pathPred func(Row) (bool, error)
	// elem, when non-nil, carries the per-element admission predicates split out
	// of pathPred (rmp #3315). The search then runs over the subgraph they admit
	// instead of enumerating every path; see shortest_path_elem.go.
	elem *elemFilter

	// edgeType is the "a type filter was requested" gate; admit is the slot-aligned
	// type column masked by the accepted set (membership, not equality). Both
	// nil/"" means no type filter.
	edgeType string

	// CSR snapshots.
	fwdVerts   []uint64
	fwdEdges   []graph.NodeID
	fwdHandles []uint64
	revVerts   []uint64
	revEdges   []graph.NodeID
	revHandles []uint64
	revToFwd   []uint64
	outBuf     []expr.Value

	// slotsRead is the operator's LIFETIME count of relationship slots read from
	// the adjacency, across every search this operator runs and across every
	// re-Init (see [ShortestPath.revMemo] for why Init runs per outer row).
	// It is what [ShortestPath.storageAccesses] reports, and it is charged one
	// add per adjacency RUN by [ShortestPath.scanRun] — never one per slot.
	slotsRead int64

	srcCol int
	dstCol int
	// minHops / maxHops bound the accepted path length. maxHops ==
	// [shortestNoMaxHops] means unbounded.
	minHops int
	maxHops int
	// totalEdgesTraversed is the aggregate per-query edge-traversal count of the
	// exhaustive path-predicate search, NOT reset per input row, so it bounds the
	// M × (per-row cost) multiplication an attacker could drive by inflating
	// source cardinality — the same defence VarLengthExpand applies (#1840).
	//
	// It counts ADMITTED ARCS, not slots read, and is a resource BUDGET rather
	// than a measurement — see [ShortestPath.storageAccesses] for why the db-hits
	// figure does not add it in.
	totalEdgesTraversed int
	// maxEdgesTraversed / maxTotalEdgesTraversed are the per-input-row and
	// aggregate per-query edge-traversal caps for the exhaustive path-predicate
	// search. They default to [defaultMaxEdgesTraversed] /
	// [defaultMaxTotalEdgesTraversed] and are overridable via [WithWorkBudget].
	maxEdgesTraversed      int
	maxTotalEdgesTraversed int

	dir Direction
	// optional controls the no-path behaviour: when true (OPTIONAL MATCH) a
	// pair with no path emits one row with a Null path; when false (MATCH) the
	// row is dropped (no output for that input row). See the openCypher
	// MATCH/OPTIONAL MATCH contract.
	optional bool
	// revMemo keeps revToFwd across re-Inits that resolve the same CSR pair.
	// Init is NOT called once per query: a shortestPath whose endpoints come from
	// an outer pattern sits under a CorrelatedApply, which re-Inits its inner plan
	// for EVERY outer row (profile: CorrelatedApply.Next → ShortestPath.Init), and
	// rebuilding the table per row once turned a large win into a 75% regression
	// on the #2236 benchmark. It is keyed on the CSR arrays rather than being a
	// once-only flag because the pair is resolved at every Init (rmp #2317) and
	// may differ between two of them; a once-only flag served a stale table then
	// (rmp #3190). See [revToFwdMemo].
	revMemo revToFwdMemo
	// revSrc, when non-nil, supplies a reverse→forward table shared across
	// executions for the pair Init resolved (rmp #3328); see [RevToFwdSource].
	revSrc RevToFwdSource

	// anchor holds the single-source tree shared by consecutive rows with a
	// common endpoint (rmp #3320); see shortest_path_tree.go.
	anchor spAnchor

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewShortestPath creates a ShortestPath operator.
//   - input is the upstream operator supplying (srcID, dstID) pairs.
//   - fwd is the forward CSR adjacency.
//   - rev is the reverse CSR (required for DirIn/DirBoth).
//   - dir is the traversal direction.
//   - srcCol / dstCol are the column indices in each input row for source and
//     destination node IDs.
//
// The returned operator has no type filter and no hop bounds; use
// [ShortestPath.WithTypeFilter] and [ShortestPath.WithHopBounds] to configure
// them.
func NewShortestPath(input Operator, src AdjacencySource, dir Direction, srcCol, dstCol int) *ShortestPath {
	if dir == 0 {
		dir = DirOut
	}
	return &ShortestPath{
		input:                  input,
		src:                    src,
		dir:                    dir,
		srcCol:                 srcCol,
		dstCol:                 dstCol,
		minHops:                1,
		maxHops:                shortestNoMaxHops,
		maxEdgesTraversed:      defaultMaxEdgesTraversed,
		maxTotalEdgesTraversed: defaultMaxTotalEdgesTraversed,
	}
}

// WithWorkBudget overrides the exhaustive path-predicate search's per-input-row
// and aggregate per-query edge-traversal caps (see [ShortestPath.maxEdgesTraversed]).
// A non-positive value leaves the corresponding default in place. It returns op
// for chaining and is primarily a testing seam; production uses the defaults.
func (op *ShortestPath) WithWorkBudget(maxPerRow, maxTotal int) *ShortestPath {
	if maxPerRow > 0 {
		op.maxEdgesTraversed = maxPerRow
	}
	if maxTotal > 0 {
		op.maxTotalEdgesTraversed = maxTotal
	}
	return op
}

// WithTypeFilter restricts traversal to edges whose forward position is present
// in filter. edgeType is the non-empty "a filter was requested" gate (typically
// the pattern's first declared relationship type). It returns op for chaining.
//
// Callers configure the operator before Init, as the planner does. The reverse
// admission answer is no longer derived from the gate — since rmp #2251 it is a
// property of the type COLUMN, which is type-set independent — so nothing derived
// from the old gate can survive this call, and the reverse→forward POSITION table
// depends on the CSR pair alone (see [ShortestPath.revMemo]).
func (op *ShortestPath) WithTypeFilter(edgeType string) *ShortestPath {
	op.edgeType = edgeType
	return op
}

// WithHopBounds sets the accepted path-length window. minHops is the minimum
// length (a zero-length src==dst path is reported only when minHops == 0);
// maxHops caps the BFS depth (math.MaxInt means unbounded, 0 no relationship at all). It
// returns op for chaining.
func (op *ShortestPath) WithHopBounds(minHops, maxHops int) *ShortestPath {
	op.minHops = minHops
	op.maxHops = maxHops
	return op
}

// WithRevToFwdSource sets the source of the reverse→forward position table
// shared across executions for the CSR pair Init resolves (rmp #3328). nil, the
// default, builds the table per operator. See [RevToFwdSource]. It returns op
// for chaining.
func (op *ShortestPath) WithRevToFwdSource(src RevToFwdSource) *ShortestPath {
	op.revSrc = src
	return op
}

// WithOptional selects the OPTIONAL MATCH no-path behaviour (emit a Null-path
// row) when optional is true; the default (false) drops the row when no path
// exists, the MATCH behaviour. It returns op for chaining.
func (op *ShortestPath) WithOptional(optional bool) *ShortestPath {
	op.optional = optional
	return op
}

// WithPathPredicate fuses a whole-path predicate onto the operator (#1786). The
// operator then returns the shortest path that SATISFIES pred (an exhaustive
// search), instead of the unconstrained shortest path. pred is called with the
// candidate's full output row. It returns op for chaining.
func (op *ShortestPath) WithPathPredicate(pred func(Row) (bool, error)) *ShortestPath {
	op.pathPred = pred
	return op
}

// Init initialises the operator.
func (op *ShortestPath) Init(ctx context.Context) error {
	op.ctx = ctx
	// Resolved NOW, not at plan-build time (rmp #2317); see [AdjacencySource]. The
	// FILTER comes from the source too: it is keyed to that adjacency's edge
	// positions, so a plan-build filter over an execution-time pair would mistype.
	op.fwd, op.rev, op.admit = op.src()
	op.fwdVerts = op.fwd.VerticesSlice()
	op.fwdEdges = op.fwd.EdgesSlice()
	op.fwdHandles = op.fwd.HandlesSlice()
	// The reverse CSR is required by a DirIn / DirBoth traversal, and — since
	// rmp #2220 — also by the DirOut two-sided search, whose backward half walks
	// dst's incoming edges. Populating the slices is O(1): they are the snapshot's
	// own arrays.
	if op.rev != nil {
		op.revVerts = op.rev.VerticesSlice()
		op.revEdges = op.rev.EdgesSlice()
		op.revHandles = op.rev.HandlesSlice()
	}
	// The reverse→forward position table is derived from the CSR pair alone, so
	// it is rebuilt only when this Init resolved a different pair from the last
	// one — see [ShortestPath.revMemo] for why Init runs per outer row.
	// The reverse→forward POSITION table is built only where the ordinary path
	// reads reverse positions all over — a DirIn / DirBoth traversal. A DirOut
	// search does not need it: its one reverse-position consumer, path
	// reconstruction, knows the edge's endpoints and resolves a single slot
	// against the forward CSR in O(deg) for each of the path's ≤ d hops
	// (resolveBackwardHop).
	//
	// rmp #2220 measured building this for DirOut as a 26% end-to-end regression
	// and concluded the O(E·d) cost was to blame. The real cause was that this
	// whole block ran once per outer ROW; the table's own cost is ~0.7 ms at
	// E=200k (BenchmarkRevToFwd). The DirOut policy is unchanged anyway: a table
	// this operator never reads is pure cost however cheap it is.
	if op.rev != nil && op.dir != DirOut {
		op.revToFwd = op.revMemo.resolve(
			op.revSrc, op.fwd, op.rev,
			op.fwdVerts, op.fwdEdges, op.fwdHandles,
			op.revVerts, op.revEdges, op.revHandles,
		)
	}
	// The reverse-side TYPE test needs NO structure of its own since rmp #2251.
	// It used to: a position-keyed filter map forced any search scanning reverse
	// slots to resolve each one's forward position first, which is either slow
	// (O(deg) per slot) or, where the mapping is unknown, permissive — and
	// permissive is how a typed shortestPath came to route over an excluded edge
	// (#2236, obstacle 2). An earlier version answered that by building a
	// reverse-position bitset per query, O(V+E) each time and once per type set.
	//
	// The type COLUMN carries the reverse answer already, built once per CSR pair
	// and independent of which types a pattern accepts, so the per-query build is
	// gone and the per-slot test is the same one word read.
	op.anchor.reset()
	return op.input.Init(ctx)
}

// Next emits one row per input row, containing the shortest path. When no path
// exists the row is emitted with a Null path (OPTIONAL MATCH) or dropped (MATCH)
// depending on the operator's optional flag.
func (op *ShortestPath) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}

		inputRow, ok, err := nextRow(op.input, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}

		srcID, dstID, valid := extractEndpoints(inputRow, op.srcCol, op.dstCol)
		if !valid {
			if op.optional {
				op.emitRow(out, inputRow, expr.Null)
				return true, nil
			}
			continue
		}

		path, found, handled, err := op.treeShortestPath(srcID, dstID, inputRow)
		switch {
		case handled:
		case op.elem != nil:
			path, found, err = op.prunedShortestPath(srcID, dstID, inputRow)
		case op.pathPred != nil:
			path, found, err = op.exhaustiveShortestPath(srcID, dstID, inputRow, nil, op.pathPred)
		default:
			path, found, err = op.bfsShortestPath(srcID, dstID)
		}
		if err != nil {
			return false, err
		}
		if !found {
			if op.optional {
				op.emitRow(out, inputRow, expr.Null)
				return true, nil
			}
			continue
		}
		op.emitRow(out, inputRow, path)
		return true, nil
	}
}

// bfsShortestPath runs BFS from src to dst and returns the first path found as
// a flat alternating list. Returns (Null, false, nil) when unreachable.
func (op *ShortestPath) bfsShortestPath(src, dst uint64) (expr.Value, bool, error) {
	if src == dst {
		if op.minHops == 0 {
			return expr.ListValue{expr.IntegerValue(int64(src))}, true, nil
		}
		// minHops >= 1 forbids the zero-length path: search for the shortest
		// non-trivial cycle back to src (a self-loop, or a longer closed
		// trail). The plain BFS below pre-marks src visited at level 0, so it
		// can never take the closing edge back to src — a dedicated
		// cycle-aware search is required (#1779).
		return op.bfsShortestCycle(src)
	}

	// Two-sided search when the configuration allows it (rmp #2220). It explores
	// Θ(b^⌈d/2⌉) against the forward-only walk's Θ(b^d) and falls back to the walk
	// below whenever it cannot answer — see shortest_path_bidir.go.
	if op.canBidirectional() {
		return op.biBFSShortestPath(src, dst)
	}
	return op.bfsShortestPathForward(src, dst)
}

// bfsShortestPathForward is the single-direction BFS. It remains the reference
// implementation the two-sided search is differentially tested against, and the
// fallback taken when no reverse CSR is available (rmp #2220).
//
// src != dst is a precondition; the caller handles the cycle case.
func (op *ShortestPath) bfsShortestPathForward(src, dst uint64) (expr.Value, bool, error) {
	// pred[nodeID] = the single predecessor entry that first discovered nodeID.
	// The sentinel for src has parent == src.
	pred := make(map[uint64]spPredEntry)
	pred[src] = spPredEntry{parent: src}

	queue := []uint64{src}
	found := false
	level := 0

	for len(queue) > 0 && !found {
		if err := op.ctx.Err(); err != nil {
			return nil, false, err
		}
		level++
		if op.maxHops != shortestNoMaxHops && level > op.maxHops {
			break
		}
		var next []uint64
		for _, node := range queue {
			if op.dir != DirIn {
				ns, f := op.spExpand(node, pred, dst, true)
				if f {
					found = true
				}
				next = append(next, ns...)
			}
			if op.dir != DirOut && op.revVerts != nil {
				ns, f := op.spExpand(node, pred, dst, false)
				if f {
					found = true
				}
				next = append(next, ns...)
			}
		}
		queue = next
	}

	if !found {
		return expr.Null, false, nil
	}
	if level < op.minHops {
		return expr.Null, false, nil
	}
	return op.reconstructList(pred, src, dst), true, nil
}

// exhParc is one directed traversal arc enumerated during an exhaustive
// path search: the neighbour reached, the per-edge stable handle (for
// relationship-uniqueness), and the hop encoding fields (handle-disambiguated
// forward position + traversal orientation) used to hydrate the per-instance
// relationship.
type exhParc struct {
	neighbour uint64
	handle    uint64
	fwdPos    uint64
	reversed  bool
}

// exhArcs enumerates every traversal arc out of node honouring op.dir: forward
// arcs unless DirIn, reverse arcs when DirIn or DirBoth. Arcs are
// de-duplicated by stable handle so an undirected edge present in both CSRs is
// considered once per node.
func (op *ShortestPath) exhArcs(node uint64) []exhParc {
	var out []exhParc
	seen := map[uint64]struct{}{}
	scan := func(isFwd bool) {
		verts, edges := op.revVerts, op.revEdges
		if isFwd {
			verts, edges = op.fwdVerts, op.fwdEdges
		}
		pos, end := op.scanRun(verts, node)
		for ; pos < end; pos++ {
			if !op.passesTypeFilter(pos, isFwd) {
				continue
			}
			h := op.relHandle(pos, isFwd)
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			fwdPos, reversed := op.resolveFwdPos(spPredEntry{rawPos: pos, fwd: isFwd})
			out = append(out, exhParc{neighbour: uint64(edges[pos]), handle: h, fwdPos: fwdPos, reversed: reversed})
		}
	}
	if op.dir != DirIn {
		scan(true)
	}
	if op.dir != DirOut && op.revVerts != nil {
		scan(false)
	}
	return out
}

// exhaustiveShortestPath returns the SHORTEST src->dst path that SATISFIES the
// fused whole-path predicate (#1786). It enumerates relationship-unique
// (edge-simple) paths in non-decreasing length order via a frontier of partial
// paths, builds each candidate's flat path-list, assembles the candidate output
// row (inputRow followed by the path column) and evaluates op.pathPred; the
// FIRST candidate the predicate accepts — necessarily of minimum satisfying
// length — is returned. The search is bounded by op.maxHops and honours
// op.ctx (#1780): the enumeration of satisfying paths can be exponential, so a
// deadline or cancellation interrupts it.
//
// f, when non-nil, prunes the enumeration to the subgraph its per-element
// predicates admit (rmp #3315), and pred is then only the remaining whole-path
// conjuncts (nil accepts every candidate). With f nil, pred is the full fused
// predicate — the #1786 behaviour.
func (op *ShortestPath) exhaustiveShortestPath(src, dst uint64, inputRow Row, f *elemFilter, pred func(Row) (bool, error)) (expr.Value, bool, error) {
	if f != nil && !f.admitNode(src) {
		return expr.Null, false, nil
	}
	// A zero-length path is a candidate only when src == dst and minHops == 0.
	if src == dst && op.minHops == 0 {
		cand := expr.ListValue{expr.IntegerValue(int64(src))}
		okPred, err := testPathCandidate(pred, inputRow, cand)
		if err != nil {
			return nil, false, err
		}
		if okPred {
			return cand, true, nil
		}
	}

	type partial struct {
		hops    []hop
		handles []uint64
		node    uint64
	}
	frontier := []partial{{node: src}}

	// Bound the exhaustive enumeration by the same explicit resource budget
	// VarLengthExpand uses (#1840): a finite hop ceiling when the pattern is
	// unbounded, plus a per-row and an aggregate edge-traversal cap. Without them
	// a hostile unsatisfiable path predicate over an unbounded pattern on a dense
	// graph drives super-exponential frontier growth bounded only by ctx (peak
	// memory, not wall-clock). Every openCypher TCK graph is tiny, so no
	// conforming query can approach these bounds (verified by the 3897 suite).
	effMaxHops := op.maxHops
	if effMaxHops == shortestNoMaxHops {
		effMaxHops = defaultMaxUnboundedHops
	}
	const ctxCheckEvery = 1024
	iter := 0
	for level := 1; len(frontier) > 0; level++ {
		if level > effMaxHops {
			break
		}
		var next []partial
		for _, pp := range frontier {
			for _, arc := range op.exhArcs(pp.node) {
				iter++
				op.totalEdgesTraversed++
				if iter > op.maxEdgesTraversed || op.totalEdgesTraversed > op.maxTotalEdgesTraversed {
					return nil, false, ErrVarLenCapExceeded
				}
				if iter&(ctxCheckEvery-1) == 0 {
					if err := op.ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				if containsRel(pp.handles, arc.handle) {
					continue // relationship-uniqueness
				}
				h := hop{dstID: arc.neighbour, fwdPos: arc.fwdPos, reversed: arc.reversed}
				if f != nil && (!f.admitRel(pp.node, h, op.fwdHandles) || !f.admitNode(arc.neighbour)) {
					continue // outside the subgraph the element predicates admit
				}
				nh := make([]hop, len(pp.hops)+1)
				copy(nh, pp.hops)
				nh[len(pp.hops)] = h
				nhandles := make([]uint64, len(pp.handles)+1)
				copy(nhandles, pp.handles)
				nhandles[len(pp.handles)] = arc.handle
				if arc.neighbour == dst && level >= op.minHops {
					cand := buildHopList(src, nh, op.fwdHandles)
					okPred, err := testPathCandidate(pred, inputRow, cand)
					if err != nil {
						return nil, false, err
					}
					if okPred {
						return cand, true, nil
					}
				}
				next = append(next, partial{node: arc.neighbour, hops: nh, handles: nhandles})
			}
		}
		frontier = next
	}
	return expr.Null, false, nil
}

// testPathCandidate assembles the candidate output row (inputRow followed by
// the candidate path-list) and evaluates pred against it. A nil pred accepts
// every candidate: the element-pruned search passes nil when no whole-path
// conjunct remains (rmp #3315).
func testPathCandidate(pred func(Row) (bool, error), inputRow Row, cand expr.ListValue) (bool, error) {
	if pred == nil {
		return true, nil
	}
	row := make(Row, len(inputRow)+1)
	copy(row, inputRow)
	row[len(inputRow)] = cand
	return pred(row)
}

// bfsShortestCycle finds the shortest non-trivial closed trail from src back to
// src (hop count >= 1), honouring relationship-uniqueness.
//
// Two algorithms are used depending on traversal direction (#1779):
//
//   - DirOut (the strictly forward `(s)-[*1..]->(s)` form): a node-keyed
//     single-predecessor BFS that treats any edge whose head is src as a
//     closing edge (see [ShortestPath.bfsShortestCycleForward]). This is sound
//     for forward-only traversal because a forward arc m->src is a distinct
//     relationship from the forward prefix arcs (per-arc identity), and the
//     prefix walk rejects any handle reuse.
//
//   - DirBoth / DirIn (the undirected `(s)-[*1..]-(s)` or reverse form): when
//     an undirected/anti-parallel edge is one handle traversable both ways, the
//     node-keyed decomposition is UNSOUND — the closing edge {m,src} can be the
//     same handle as the shortest-prefix edge {src,m}, so it would miss the true
//     shortest edge-simple cycle (the a-b-c-a triangle trap). The Itai & Rodeh
//     1978 branch-collision algorithm is used instead (see
//     [ShortestPath.bfsShortestCycleBranch]).
func (op *ShortestPath) bfsShortestCycle(src uint64) (expr.Value, bool, error) {
	if op.maxHops < 1 {
		return expr.Null, false, nil // a cycle has a relationship
	}
	if op.dir == DirBoth {
		return op.bfsShortestCycleBranch(src)
	}
	return op.bfsShortestCycleForward(src)
}

// bfsShortestCycleForward is the forward-only (DirOut) shortest-cycle search:
// the shortest cycle length is L* = min over in-neighbours m of src of
// (dist(src, m) + 1). A shortest src->m path followed by the closing edge
// m->src is an optimal witness; for L* >= 3 the witness is automatically
// edge-simple (a shortest path from src is node-simple and never re-enters
// src). The prefix-reuse guard ([ShortestPath.prefixReusesEdge]) rejects the
// L* == 2 case where the closing arc would reuse the opening arc's handle. A
// self-loop src->src is the L* == 1 case, captured at seeding.
func (op *ShortestPath) bfsShortestCycleForward(src uint64) (expr.Value, bool, error) {
	// pred[nodeID] = the single predecessor entry that first discovered nodeID
	// (excluding src, which is the cycle anchor and never a discovery target).
	pred := make(map[uint64]spPredEntry)

	// closing records the edge that returns to src and the node it left from.
	var (
		closingParent uint64
		closingPos    uint64
		closingFwd    bool
		found         bool
	)

	// expandFromCycle scans node's forward/reverse edges. A neighbour == src is
	// the closing hop; any other unvisited neighbour is a normal discovery.
	// The closing edge is rejected if its physical relationship is already on
	// the src->node prefix (relationship-uniqueness). The prefix is a shortest
	// path from src so it is node-simple; the only feasible reuse is an
	// undirected/anti-parallel edge re-traversed in the opposite direction
	// (which shares its handle), but the prefix walk covers the general case.
	expandFromCycle := func(node uint64, _ int) []uint64 {
		var next []uint64
		scan := func(isFwd bool) {
			verts, edges := op.revVerts, op.revEdges
			if isFwd {
				verts, edges = op.fwdVerts, op.fwdEdges
			}
			pos, end := op.scanRun(verts, node)
			for ; pos < end; pos++ {
				if !op.passesTypeFilter(pos, isFwd) {
					continue
				}
				neighbour := uint64(edges[pos])
				if op.elem != nil && !op.admitArc(node, neighbour, pos, isFwd) {
					continue // outside the subgraph the element predicates admit
				}
				if neighbour == src {
					// Closing edge back to src. The first edge-simple closing
					// edge found at this (minimum) BFS level wins.
					if found {
						continue
					}
					if op.prefixReusesEdge(pred, src, node, op.relHandle(pos, isFwd)) {
						continue
					}
					closingParent = node
					closingPos = pos
					closingFwd = isFwd
					found = true
					continue
				}
				if _, visited := pred[neighbour]; visited {
					continue
				}
				pred[neighbour] = spPredEntry{parent: node, rawPos: pos, fwd: isFwd}
				next = append(next, neighbour)
			}
		}
		if op.dir != DirIn {
			scan(true)
		}
		if op.dir != DirOut && op.revVerts != nil {
			scan(false)
		}
		return next
	}

	// Level-1 seeding from src. A self-loop src->src closes the cycle at length 1.
	queue := expandFromCycle(src, 1)
	level := 1

	for !found && len(queue) > 0 {
		if err := op.ctx.Err(); err != nil {
			return nil, false, err
		}
		level++
		if op.maxHops != shortestNoMaxHops && level > op.maxHops {
			break
		}
		var next []uint64
		for _, node := range queue {
			next = append(next, expandFromCycle(node, level)...)
		}
		queue = next
	}

	if !found {
		return expr.Null, false, nil
	}
	if level < op.minHops {
		return expr.Null, false, nil
	}

	// Reconstruct: walk pred from closingParent back to src (the src->...->m
	// prefix), then append the closing edge m->src.
	var hops []hop
	cur := closingParent
	for cur != src {
		entry := pred[cur]
		fwdPos, reversed := op.resolveFwdPos(entry)
		hops = append(hops, hop{dstID: cur, fwdPos: fwdPos, reversed: reversed})
		cur = entry.parent
	}
	for i, j := 0, len(hops)-1; i < j; i, j = i+1, j-1 {
		hops[i], hops[j] = hops[j], hops[i]
	}
	// Closing hop m->src.
	closeFwd, closeRev := op.resolveFwdPos(spPredEntry{parent: closingParent, rawPos: closingPos, fwd: closingFwd})
	hops = append(hops, hop{dstID: src, fwdPos: closeFwd, reversed: closeRev})
	return buildHopList(src, hops, op.fwdHandles), true, nil
}

// srcBranchSentinel is the branch tag of the cycle anchor src itself. It must
// not equal any real edge handle so that a non-tree arc incident on src (a
// distinct parallel edge or a self-loop's closing comparison) always satisfies
// the branch-inequality test. Real handles begin at 1, so the maximum uint64 is
// a safe reserved value.
const srcBranchSentinel = ^uint64(0)

// scanArc is one examined arc out of a node during the branch-collision search:
// the neighbour reached, the per-edge stable handle, and the
// handle-disambiguated forward position / traversal direction used for
// per-instance hydration. fwdPos is ALWAYS a forward-CSR position (already
// resolved through [ShortestPath.resolveFwdPos]); reversed is the traversal
// orientation. Because fwdPos is pre-resolved, a hop built directly from a
// scanArc never re-runs reverse→forward resolution (the lossy round-trip that a
// prior prototype got wrong).
type scanArc struct {
	neighbour uint64
	handle    uint64
	fwdPos    uint64
	reversed  bool
}

// branchPred is a BFS-tree predecessor in the branch-collision search. It keeps
// the parent node and the FULLY-RESOLVED arc that discovered the child, so
// reconstruction reads the forward position and orientation directly without
// any reverse→forward remapping.
type branchPred struct {
	parent uint64
	arc    scanArc
}

// hopForTraversal resolves the hop that traverses the edge identified by handle
// h from node `from` to node `to`, in that traversal direction. It is the
// hydration-correct primitive for the undirected shortest-cycle reconstruction:
// the emitted (fwdPos, reversed) pair always points the relationship hydrator at
// the edge's TRUE stored direction, so the per-instance type and properties
// resolve regardless of which of an undirected edge's two symmetric forward arcs
// was traversed during the search.
//
//   - When the edge is STORED from->to, a forward-CSR arc from->to carries h:
//     emit reversed=false with that forward position; the hydrator's storage
//     pair (from,to) then matches the by-handle store.
//   - Otherwise the edge is STORED to->from (an undirected reverse hop or a
//     directed edge traversed against its arrow): the forward-CSR arc to->from
//     carries h. Emit reversed=true with THAT position; the hydrator swaps its
//     storage pair to (to,from), matching the by-handle store, and renders the
//     hop as a reverse traversal.
//
// When no handle column is present (a simple directed snapshot) the per-slot
// handle falls back to the forward position itself, which is still unique per
// arc, so the lookup remains correct.
func (op *ShortestPath) hopForTraversal(from, to, h uint64) hop {
	// Forward arc from->to carrying h (edge stored in traversal direction).
	if from+1 < uint64(len(op.fwdVerts)) {
		for pos := op.fwdVerts[from]; pos < op.fwdVerts[from+1]; pos++ {
			if uint64(op.fwdEdges[pos]) == to && op.relHandle(pos, true) == h {
				return hop{dstID: to, fwdPos: pos, reversed: false}
			}
		}
	}
	// Forward arc to->from carrying h (edge stored against traversal direction).
	if to+1 < uint64(len(op.fwdVerts)) {
		for pos := op.fwdVerts[to]; pos < op.fwdVerts[to+1]; pos++ {
			if uint64(op.fwdEdges[pos]) == from && op.relHandle(pos, true) == h {
				return hop{dstID: to, fwdPos: pos, reversed: true}
			}
		}
	}
	// Fallback (should not occur for a handle taken from the live CSR): emit a
	// forward hop with no resolvable position so hydration degrades to the
	// declared type rather than panicking.
	return hop{dstID: to, fwdPos: h, reversed: false}
}

// branchArcs enumerates every distinct undirected arc out of node for the
// DirBoth shortest-cycle search. It scans both the forward and the reverse CSR
// (so a graph queried with `-[*1..]-` sees both orientations) and
// de-duplicates by stable handle, because a self-loop appears in both the
// forward and the reverse run of its node and would otherwise be visited twice
// from it. Each returned arc carries the handle-disambiguated forward
// position and traversal direction so the emitted hop hydrates the correct
// per-instance relationship type and properties.
func (op *ShortestPath) branchArcs(node uint64, seen map[uint64]struct{}) []scanArc {
	var out []scanArc
	scan := func(isFwd bool) {
		verts, edges := op.revVerts, op.revEdges
		if isFwd {
			verts, edges = op.fwdVerts, op.fwdEdges
		}
		pos, end := op.scanRun(verts, node)
		for ; pos < end; pos++ {
			if !op.passesTypeFilter(pos, isFwd) {
				continue
			}
			h := op.relHandle(pos, isFwd)
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			if op.elem != nil && !op.admitArc(node, uint64(edges[pos]), pos, isFwd) {
				continue // outside the subgraph the element predicates admit
			}
			fwdPos, reversed := op.resolveFwdPos(spPredEntry{rawPos: pos, fwd: isFwd})
			out = append(out, scanArc{
				neighbour: uint64(edges[pos]),
				handle:    h,
				fwdPos:    fwdPos,
				reversed:  reversed,
			})
		}
	}
	scan(true)
	if op.revVerts != nil {
		scan(false)
	}
	return out
}

// bfsShortestCycleBranch is the UNDIRECTED (DirBoth) shortest-cycle search,
// implementing the Itai & Rodeh (1978) branch-collision method (#1785). A
// node-keyed single-predecessor BFS is UNSOUND here because an undirected edge
// is one handle traversable both ways, so the closing edge {m,src} can be the
// SAME handle as the shortest-prefix edge {src,m} (the a-b-c-a triangle needs a
// non-shortest prefix that node-keyed BFS never explores).
//
// The method tags every node with branch[node] = the HANDLE of the first
// s-incident edge on its BFS-tree arm (keyed on the handle, not the level-1
// node: two distinct parallel s—m edges are distinct branches). Branch tags
// propagate only along tree edges, so two nodes with different tags share no
// node but src (in a BFS tree each node has one parent ⇒ one tag). A non-tree
// arc e=(u,v) with branch[u] != branch[v] therefore closes an EDGE-SIMPLE cycle
// of length dist[u]+dist[v]+1: arm s->u + e + reverse(arm v->s). The minimum
// such length, together with the length-1 self-loop and length-2
// distinct-parallel special cases at src, is the shortest cycle through src.
func (op *ShortestPath) bfsShortestCycleBranch(src uint64) (expr.Value, bool, error) {
	dist := map[uint64]int{src: 0}
	bpred := make(map[uint64]branchPred) // BFS-tree predecessor (src excluded)
	branch := make(map[uint64]uint64)    // branch tag per discovered node

	branchOf := func(node uint64) uint64 {
		if node == src {
			return srcBranchSentinel
		}
		return branch[node]
	}

	// Best witness found so far.
	var (
		found     bool
		bestLen   int
		wU, wV    uint64 // witness arm endpoints (cycle = src->u + e + reverse(v->src))
		wArc      scanArc
		selfLoop  bool    // best witness is a length-1 self-loop
		selfArc   scanArc // the self-loop arc
		dparallel bool    // best witness is a length-2 distinct-parallel pair
		dpFirst   scanArc // first src->m arc
		dpSecond  scanArc // second src->m arc (distinct handle)
	)

	consider := func(u, v uint64, arc scanArc) {
		l := dist[u] + dist[v] + 1
		if found && l >= bestLen {
			return
		}
		found, bestLen = true, l
		wU, wV, wArc = u, v, arc
		selfLoop, dparallel = false, false
	}

	// Level-1 seeding from src. A self-loop is the length-1 case; a second
	// distinct-handle arc to an already-seen neighbour m is the length-2 case.
	seedSeen := map[uint64]struct{}{}
	firstArcTo := map[uint64]scanArc{}
	var frontier []uint64
	for _, arc := range op.branchArcs(src, seedSeen) {
		if arc.neighbour == src {
			// Self-loop {src,src}: a length-1 edge-simple cycle.
			if !found || 1 < bestLen {
				found, bestLen = true, 1
				selfLoop, dparallel = true, false
				selfArc = arc
			}
			continue
		}
		if prev, ok := firstArcTo[arc.neighbour]; ok {
			// Second distinct edge src—m: a length-2 edge-simple cycle.
			if !found || 2 < bestLen {
				found, bestLen = true, 2
				dparallel, selfLoop = true, false
				dpFirst, dpSecond = prev, arc
			}
			continue
		}
		firstArcTo[arc.neighbour] = arc
		dist[arc.neighbour] = 1
		branch[arc.neighbour] = arc.handle
		bpred[arc.neighbour] = branchPred{parent: src, arc: arc}
		frontier = append(frontier, arc.neighbour)
	}

	// Level >= 1 BFS over the frontier, examining every non-tree arc for a
	// branch collision. At iteration start, frontier holds the nodes at distance
	// `level`; tree edges discover the level+1 nodes.
	for level := 1; len(frontier) > 0; level++ {
		if err := op.ctx.Err(); err != nil {
			return nil, false, err
		}
		if op.maxHops != shortestNoMaxHops && level >= op.maxHops {
			break
		}
		var next []uint64
		for _, u := range frontier {
			seen := map[uint64]struct{}{}
			for _, arc := range op.branchArcs(u, seen) {
				v := arc.neighbour
				// Skip the tree arc back to u's parent (same physical handle).
				if pe, ok := bpred[u]; ok && pe.arc.handle == arc.handle {
					continue
				}
				vDist, disc := dist[v]
				if !disc {
					// Tree edge: discover v at level+1, inheriting u's branch.
					dist[v] = level + 1
					branch[v] = branchOf(u)
					bpred[v] = branchPred{parent: u, arc: arc}
					next = append(next, v)
					continue
				}
				if vDist == 0 {
					continue // arc into src: covered by the seeding special cases
				}
				// Non-tree arc u->v with v already discovered. A branch collision
				// closes an edge-simple cycle of length dist[u]+dist[v]+1.
				if branchOf(u) != branchOf(v) {
					consider(u, v, arc)
				}
			}
		}
		// Once the next frontier sits at distance d=level+1, the shortest cycle a
		// future collision could still form is (d-1)+d+1 = 2d-1 (a node at d-1
		// colliding with one at d). Stop as soon as that cannot beat the best
		// (2d-1 >= bestLen, equivalently 2d > bestLen for integers).
		if found && 2*(level+1) > bestLen {
			break
		}
		frontier = next
	}

	// A collision found while expanding the last admitted level can close a
	// cycle longer than maxHops (up to 2*maxHops-1): no cycle within the bound
	// exists then, since every one of them is witnessed below that level.
	if !found || bestLen < op.minHops || (op.maxHops != shortestNoMaxHops && bestLen > op.maxHops) {
		return expr.Null, false, nil
	}

	switch {
	case selfLoop:
		hops := []hop{op.hopForTraversal(src, src, selfArc.handle)}
		return buildHopList(src, hops, op.fwdHandles), true, nil
	case dparallel:
		// src -> m (first arc), then m -> src (second, distinct-handle arc).
		m := dpFirst.neighbour
		hops := []hop{
			op.hopForTraversal(src, m, dpFirst.handle),
			op.hopForTraversal(m, src, dpSecond.handle),
		}
		return buildHopList(src, hops, op.fwdHandles), true, nil
	default:
		return buildHopList(src, op.assembleBranchCycle(bpred, src, wU, wV, wArc), op.fwdHandles), true, nil
	}
}

// assembleBranchCycle builds the src->u arm, the joining edge u->v, and the
// reversed v->src arm into a single src-ordered hop list. The joining edge is
// emitted in its u->v orientation; the second arm is the v->src BFS-tree path
// walked toward src, so each of its arcs is emitted with its traversal
// direction flipped (the tree recorded it as parent->child, the cycle traverses
// child->parent).
func (op *ShortestPath) assembleBranchCycle(bpred map[uint64]branchPred, src, u, v uint64, join scanArc) []hop {
	// Build the ordered traversal node+handle sequence
	// src -> … -> u -> v -> … -> src, then resolve each step into a
	// hydration-correct hop via [ShortestPath.hopForTraversal] (which points the
	// hydrator at the edge's TRUE stored direction regardless of which symmetric
	// arc the search traversed).
	type step struct {
		from, to uint64
		handle   uint64
	}

	// Arm 1: src -> … -> u. Walk the BFS tree from u back to src collecting
	// (parent->child, handle), then reverse to src-forward order.
	var arm1 []step
	cur := u
	for cur != src {
		e := bpred[cur]
		arm1 = append(arm1, step{from: e.parent, to: cur, handle: e.arc.handle})
		cur = e.parent
	}
	for i, j := 0, len(arm1)-1; i < j; i, j = i+1, j-1 {
		arm1[i], arm1[j] = arm1[j], arm1[i]
	}

	steps := arm1
	// Joining step u -> v.
	steps = append(steps, step{from: u, to: v, handle: join.handle})

	// Arm 2: v -> … -> src, traversed child->parent (the BFS tree recorded each
	// arc as parent->child).
	cur = v
	for cur != src {
		e := bpred[cur]
		steps = append(steps, step{from: cur, to: e.parent, handle: e.arc.handle})
		cur = e.parent
	}

	hops := make([]hop, len(steps))
	for i, s := range steps {
		hops[i] = op.hopForTraversal(s.from, s.to, s.handle)
	}
	return hops
}

// relHandle returns the stable per-edge identity of the relationship at CSR
// position pos (forward CSR when isFwd, otherwise reverse CSR). It uses the
// per-slot stable handle when available — essential for an undirected/
// anti-parallel edge, whose two stored arcs occupy DIFFERENT CSR positions but
// share ONE handle, so a handle comparison recognises a reverse re-traversal of
// the same physical edge. When handles are absent (a simple directed snapshot
// with no parallel edges) it falls back to the handle-disambiguated forward
// position, which is unique per relationship there.
func (op *ShortestPath) relHandle(pos uint64, isFwd bool) uint64 {
	if isFwd {
		if op.fwdHandles != nil && pos < uint64(len(op.fwdHandles)) {
			return op.fwdHandles[pos]
		}
		return pos
	}
	if op.revHandles != nil && pos < uint64(len(op.revHandles)) {
		return op.revHandles[pos]
	}
	return op.resolvedFwdPosOrSelf(pos)
}

// prefixReusesEdge reports whether the relationship identified by handle h
// already appears on the shortest src->node prefix recorded in pred. The walk
// terminates at src (the cycle anchor, absent from pred). Used to enforce
// relationship-uniqueness on the closing edge of a cycle.
func (op *ShortestPath) prefixReusesEdge(pred map[uint64]spPredEntry, src, node, h uint64) bool {
	cur := node
	for cur != src {
		entry := pred[cur]
		if op.relHandle(entry.rawPos, entry.fwd) == h {
			return true
		}
		cur = entry.parent
	}
	return false
}

// scanRun returns the half-open slot range [pos, end) of node's adjacency run in
// verts, and charges its WHOLE length to the operator's storage-access counter.
// An out-of-range node yields the empty range and is charged nothing.
//
// # Why one add per run is an exact count, not an approximation
//
// Every caller is a loop of the form `for ; pos < end; pos++` whose body only
// ever `continue`s: no scan in either operator breaks out of an adjacency run
// early, so the number of slots the loop touches is exactly `end - pos`. The
// same expression therefore produces the loop bound and the charge, which is
// what keeps them from drifting — a per-slot increment would count the same
// number at one add per slot instead of one per run. That the two agree was not
// argued but MEASURED: a temporary per-slot probe with a panic on disagreement
// ran the cypher and exec suites with zero disagreements, and halving one charge
// site made it fire (rmp #2763).
//
// Charging a slot the relationship-type filter then rejects is deliberate and is
// the same definition [Expand.storageAccesses] uses: the slot was read before it
// could be judged. Neo4j 5.26.16 charges it the same way, inside the loop whose
// condition is the type selection.
func (op *ShortestPath) scanRun(verts []uint64, node uint64) (pos, end uint64) {
	if node+1 >= uint64(len(verts)) {
		return 0, 0
	}
	pos, end = verts[node], verts[node+1]
	op.slotsRead += int64(end - pos)
	return pos, end
}

// spExpand explores edges of node, recording new discoveries in pred. isFwd
// selects forward vs reverse adjacency. found reports whether dst was reached.
func (op *ShortestPath) spExpand(node uint64, pred map[uint64]spPredEntry, dst uint64, isFwd bool) (newNodes []uint64, found bool) {
	verts, edges := op.revVerts, op.revEdges
	if isFwd {
		verts, edges = op.fwdVerts, op.fwdEdges
	}
	pos, end := op.scanRun(verts, node)
	for ; pos < end; pos++ {
		if !op.passesTypeFilter(pos, isFwd) {
			continue
		}
		neighbour := uint64(edges[pos])
		if _, visited := pred[neighbour]; visited {
			continue
		}
		if op.elem != nil && !op.admitArc(node, neighbour, pos, isFwd) {
			continue
		}
		pred[neighbour] = spPredEntry{parent: node, rawPos: pos, fwd: isFwd}
		newNodes = append(newNodes, neighbour)
		if neighbour == dst {
			found = true
		}
	}
	return newNodes, found
}

// reconstructList walks the predecessor map dst→src and builds the flat
// alternating path list [srcID, fwdPos0, dst0, dir0, …] (stride [VLEHopStride]).
func (op *ShortestPath) reconstructList(pred map[uint64]spPredEntry, src, dst uint64) expr.ListValue {
	var hops []hop
	cur := dst
	for cur != src {
		entry := pred[cur]
		fwdPos, reversed := op.resolveFwdPos(entry)
		hops = append(hops, hop{dstID: cur, fwdPos: fwdPos, reversed: reversed})
		cur = entry.parent
	}
	// hops is [dst→…→src]; reverse to [src→…→dst].
	for i, j := 0, len(hops)-1; i < j; i, j = i+1, j-1 {
		hops[i], hops[j] = hops[j], hops[i]
	}
	return buildHopList(src, hops, op.fwdHandles)
}

func (op *ShortestPath) emitRow(out *Row, inputRow Row, pathVal expr.Value) {
	*out = appendValue(&op.outBuf, inputRow, pathVal)
}

// passesTypeFilter reports whether the edge at CSR position pos (in the forward
// CSR when isFwd, otherwise the reverse CSR) is accepted by the relationship-
// type filter. When no filter is configured all edges pass.
func (op *ShortestPath) passesTypeFilter(pos uint64, isFwd bool) bool {
	if op.edgeType == "" {
		return true
	}
	fwdPos := pos
	if !isFwd {
		// Prefer the column's own reverse answer: it is keyed by the very position
		// being tested, so it needs no resolution step and has no unknown case.
		if admitted, known := op.admit.Rev(pos); known {
			return admitted
		}
		// The resolution must report whether it SUCCEEDED, not signal failure by
		// returning the input. resolvedFwdPosOrSelf returns revPos both when the
		// mapping is unknown and when it legitimately resolves to the same index —
		// and the second case is not exotic: with a single edge 0→1 both CSRs hold
		// one slot at index 0, so revToFwd[0] == 0. Reading `fwdPos == pos` as
		// "unresolvable, stay permissive" therefore skipped the filter on a
		// perfectly known slot and admitted an edge the filter excludes, which is
		// what made a DirIn search return a path over an excluded hop (rmp #2236).
		resolved, known := op.resolveFwdPosKnown(pos)
		if !known {
			// Genuinely unresolvable: there is nothing to test against, so stay
			// permissive (mirrors VLE's fwdAbsPos==absPos fallback for the rare
			// out-of-range case).
			return true
		}
		fwdPos = resolved
	}
	return op.admit.Fwd(fwdPos)
}

// resolveFwdPos returns the handle-disambiguated forward edge position and the
// reversed flag for a predecessor entry, used both for the type filter and for
// per-instance hydration.
func (op *ShortestPath) resolveFwdPos(e spPredEntry) (fwdPos uint64, reversed bool) {
	if e.fwd {
		return e.rawPos, false
	}
	return op.resolvedFwdPosOrSelf(e.rawPos), true
}

// resolveFwdPosKnown maps a reverse-CSR position to its forward counterpart and
// reports whether that mapping is KNOWN.
//
// The boolean exists because the position alone cannot carry the answer: a
// resolved mapping may equal revPos, so no sentinel value drawn from the position
// space can distinguish "resolved to the same index" from "not resolved". Any
// caller whose decision differs between those two cases — the type filter does —
// must use this form rather than [ShortestPath.resolvedFwdPosOrSelf].
func (op *ShortestPath) resolveFwdPosKnown(revPos uint64) (uint64, bool) {
	if op.revToFwd != nil && revPos < uint64(len(op.revToFwd)) {
		if mapped := op.revToFwd[revPos]; mapped != unresolvedFwdPos {
			return mapped, true
		}
	}
	return revPos, false
}

// resolvedFwdPosOrSelf maps a reverse-CSR position to its forward counterpart,
// falling back to the reverse position itself when unresolved. It is for callers
// that want a usable position either way — path hydration, where the reverse
// position is a serviceable stand-in — and NOT for a caller that must know
// whether the mapping succeeded; see [ShortestPath.resolveFwdPosKnown].
func (op *ShortestPath) resolvedFwdPosOrSelf(revPos uint64) uint64 {
	pos, _ := op.resolveFwdPosKnown(revPos)
	return pos
}

// storageAccesses reports the relationship slots this operator's searches
// actually read. It implements the storageAccessCounter marker in profile.go, so
// PROFILE renders this operator's cell as MEASURED rather than as the "?" it
// showed from rmp #2760 until rmp #2763, and as the bare 0 it showed before that.
//
// # What it counts
//
// Every adjacency run every search walks, in whichever CSR it walked it, whatever
// became of each slot — traversed, rejected by the relationship-type filter,
// skipped as already discovered, or dropped as a duplicate handle. That is the
// definition [Expand.storageAccesses] uses and the one Neo4j 5.26.16 uses, and it
// covers all five scanning sites:
//
//   - [ShortestPath.biScan], the two-sided BFS — the COMMON path, and the one
//     that made this figure necessary: it was the whole of a typical
//     shortestPath's storage work and nothing counted it;
//   - [ShortestPath.spExpand], the forward-only BFS the two-sided search falls
//     back to;
//   - the DirOut cycle search's scan ([ShortestPath.bfsShortestCycleForward]);
//   - [ShortestPath.branchArcs], the DirBoth branch-collision cycle search;
//   - [ShortestPath.exhArcs], the exhaustive path-predicate search.
//
// The figure survives re-Init, so an operator driven once per outer row under a
// CorrelatedApply — which is how a shortestPath whose endpoints come from an
// outer pattern is planned — reports its whole lifetime and not its last
// invocation.
//
// # Why totalEdgesTraversed is NOT added to it
//
// [ShortestPath.totalEdgesTraversed] is the exhaustive search's resource BUDGET.
// It counts the arcs [ShortestPath.exhArcs] RETURNED — post type filter, post
// handle de-duplication — for the same runs this counter charges the slots of.
// Adding the two would count one walk twice under two different definitions and
// report up to 2x the storage work on the only path where both are live. So the
// exhaustive search contributes here through its slot charge like every other
// search, one definition throughout, and the budget stays a budget.
//
// # Why this costs a non-PROFILE run nothing measurable
//
// The charge is one add per adjacency RUN, not per slot: [ShortestPath.scanRun]
// computes the loop's own bound and banks its length in the same expression. A
// run of degree d therefore costs one subtraction and one add against d
// iterations that each call the type filter and probe at least one map. There is
// no per-slot increment and nothing is threaded through any accessor.
//
// # What is deliberately OUTSIDE the figure
//
// Three reads, all of them position RECOVERY rather than search, and all of the
// same kind as the property reads no operator's db-hits count (see
// [StorageRecordScan]):
//
//   - [ShortestPath.scanFwdPos] and [ShortestPath.hopForTraversal], which scan a
//     node's forward run to recover ONE hop's forward position at reconstruction
//     time. They run over the found path's ≤ d hops, never over the search.
//   - buildRevToFwd, called from Init. It walks both CSRs whole to build a
//     position table; it is index construction, not a search read, and charging
//     it would make the figure a function of the graph's size rather than of the
//     work the search did.
func (op *ShortestPath) storageAccesses() int64 { return op.slotsRead }

// Close closes the input operator.
func (op *ShortestPath) Close() error {
	op.outBuf = nil
	op.anchor.release()
	return op.input.Close()
}

// ─────────────────────────────────────────────────────────────────────────────
// AllShortestPaths
// ─────────────────────────────────────────────────────────────────────────────

// AllShortestPaths is a Volcano pipeline operator that, for each input row,
// finds all paths of minimum length from srcCol to dstCol and emits one output
// row per path, each carrying the flat alternating path list (stride
// [VLEHopStride]).
//
// AllShortestPaths is NOT safe for concurrent use.
type AllShortestPaths struct {
	input Operator
	// src yields the adjacency, resolved in Init rather than held from plan-build
	// time. See [AdjacencySource].
	src AdjacencySource
	fwd CSRAdjacency
	rev CSRAdjacency

	ctx context.Context //nolint:containedctx // stored for per-Next ctx check

	// admit is the slot-aligned relationship-type admission view keyed to this
	// Init's adjacency (rmp #2251); see [RelTypeAdmit].
	admit RelTypeAdmit
	// pathPred, when non-nil, is a whole-path predicate referencing the path
	// variable (#1786). The operator then runs an EXHAUSTIVE search returning ALL
	// shortest paths that SATISFY the predicate (the minimum satisfying length),
	// rather than all unconstrained shortest paths.
	pathPred func(Row) (bool, error)
	// elem, when non-nil, carries the per-element admission predicates split out
	// of pathPred (rmp #3315); see [ShortestPath.elem].
	elem *elemFilter

	edgeType string

	// CSR snapshots.
	fwdVerts   []uint64
	fwdEdges   []graph.NodeID
	fwdHandles []uint64
	revVerts   []uint64
	revEdges   []graph.NodeID
	revHandles []uint64
	revToFwd   []uint64
	// revMemo keeps revToFwd across re-Inits that resolve the same CSR pair, so a
	// CorrelatedApply re-Initing this operator once per outer row builds the table
	// once rather than once per row (rmp #2243). See [revToFwdMemo].
	revMemo revToFwdMemo
	// revSrc, when non-nil, supplies a reverse→forward table shared across
	// executions for the pair Init resolved (rmp #3328); see [RevToFwdSource].
	revSrc RevToFwdSource
	// anchor holds the single-source tree shared by consecutive rows with a
	// common endpoint (rmp #3320); see shortest_path_tree.go.
	anchor spAnchor
	// per-input-row state
	inputRow Row
	pending  []expr.ListValue // collected paths from last BFS
	outBuf   []expr.Value

	// slotsRead is the operator's LIFETIME count of relationship slots read from
	// the adjacency, across every search and every re-Init. It is what
	// [AllShortestPaths.storageAccesses] reports, and it is charged one add per
	// adjacency RUN by [AllShortestPaths.scanRun] — never one per slot.
	slotsRead int64

	srcCol     int
	dstCol     int
	minHops    int
	maxHops    int
	pendingIdx int
	// totalEdgesTraversed is the aggregate per-query edge-traversal count of the
	// exhaustive path-predicate search, NOT reset per input row (see the same
	// field on [ShortestPath]) (#1840). It counts ADMITTED ARCS rather than slots
	// read and is a resource BUDGET, not a measurement; see
	// [AllShortestPaths.storageAccesses].
	totalEdgesTraversed int
	// maxEdgesTraversed / maxTotalEdgesTraversed are the per-input-row and
	// aggregate per-query edge-traversal caps (see [ShortestPath]); overridable
	// via [AllShortestPaths.WithWorkBudget].
	maxEdgesTraversed      int
	maxTotalEdgesTraversed int

	dir         Direction
	optional    bool
	inputEOS    bool
	pendingNull bool // emit one Null-path row (OPTIONAL MATCH, no path found)

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewAllShortestPaths creates an AllShortestPaths operator. Like
// [NewShortestPath] it starts with no type filter and minHops == 1; configure
// via [AllShortestPaths.WithTypeFilter] and [AllShortestPaths.WithHopBounds].
func NewAllShortestPaths(input Operator, src AdjacencySource, dir Direction, srcCol, dstCol int) *AllShortestPaths {
	if dir == 0 {
		dir = DirOut
	}
	return &AllShortestPaths{
		input:                  input,
		src:                    src,
		dir:                    dir,
		srcCol:                 srcCol,
		dstCol:                 dstCol,
		minHops:                1,
		maxHops:                shortestNoMaxHops,
		maxEdgesTraversed:      defaultMaxEdgesTraversed,
		maxTotalEdgesTraversed: defaultMaxTotalEdgesTraversed,
	}
}

// WithWorkBudget overrides the exhaustive path-predicate search's per-input-row
// and aggregate per-query edge-traversal caps (see [ShortestPath.WithWorkBudget]).
// A non-positive value leaves the corresponding default in place. It returns op
// for chaining and is primarily a testing seam; production uses the defaults.
func (op *AllShortestPaths) WithWorkBudget(maxPerRow, maxTotal int) *AllShortestPaths {
	if maxPerRow > 0 {
		op.maxEdgesTraversed = maxPerRow
	}
	if maxTotal > 0 {
		op.maxTotalEdgesTraversed = maxTotal
	}
	return op
}

// WithTypeFilter restricts traversal to edges whose forward position is present
// in filter. It returns op for chaining.
func (op *AllShortestPaths) WithTypeFilter(edgeType string) *AllShortestPaths {
	op.edgeType = edgeType
	return op
}

// WithHopBounds sets the accepted path-length window; see
// [ShortestPath.WithHopBounds]. It returns op for chaining.
func (op *AllShortestPaths) WithHopBounds(minHops, maxHops int) *AllShortestPaths {
	op.minHops = minHops
	op.maxHops = maxHops
	return op
}

// WithRevToFwdSource sets the source of the reverse→forward position table
// shared across executions for the CSR pair Init resolves (rmp #3328). nil, the
// default, builds the table per operator. See [RevToFwdSource]. It returns op
// for chaining.
func (op *AllShortestPaths) WithRevToFwdSource(src RevToFwdSource) *AllShortestPaths {
	op.revSrc = src
	return op
}

// WithOptional selects the OPTIONAL MATCH no-path behaviour (emit a single
// Null-path row) when optional is true; the default (false) drops the row. It
// returns op for chaining.
func (op *AllShortestPaths) WithOptional(optional bool) *AllShortestPaths {
	op.optional = optional
	return op
}

// WithPathPredicate fuses a whole-path predicate onto the operator (#1786). The
// operator then returns ALL shortest paths that SATISFY pred (an exhaustive
// search at the minimum satisfying length), instead of all unconstrained
// shortest paths. pred is called with each candidate's full output row. It
// returns op for chaining.
func (op *AllShortestPaths) WithPathPredicate(pred func(Row) (bool, error)) *AllShortestPaths {
	op.pathPred = pred
	return op
}

// Init initialises the operator.
func (op *AllShortestPaths) Init(ctx context.Context) error {
	op.ctx = ctx
	// Resolved NOW, not at plan-build time (rmp #2317); see [AdjacencySource]. The
	// FILTER comes from the source too: it is keyed to that adjacency's edge
	// positions, so a plan-build filter over an execution-time pair would mistype.
	op.fwd, op.rev, op.admit = op.src()
	op.fwdVerts = op.fwd.VerticesSlice()
	op.fwdEdges = op.fwd.EdgesSlice()
	op.fwdHandles = op.fwd.HandlesSlice()
	if op.dir != DirOut && op.rev != nil {
		op.revVerts = op.rev.VerticesSlice()
		op.revEdges = op.rev.EdgesSlice()
		op.revHandles = op.rev.HandlesSlice()
		// Rebuilt only when this Init resolved a different CSR pair from the last;
		// see [revToFwdMemo] for why Init runs once per outer row.
		op.revToFwd = op.revMemo.resolve(
			op.revSrc, op.fwd, op.rev,
			op.fwdVerts, op.fwdEdges, op.fwdHandles,
			op.revVerts, op.revEdges, op.revHandles,
		)
	}
	op.pending = op.pending[:0]
	op.pendingIdx = 0
	op.pendingNull = false
	op.inputRow = nil
	op.inputEOS = false
	op.anchor.reset()
	return op.input.Init(ctx)
}

// Next emits one row per shortest path per input row. With no path: one
// Null-path row (OPTIONAL MATCH) or no row (MATCH).
func (op *AllShortestPaths) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}

		// Emit pending paths for the current input row.
		if op.pendingIdx < len(op.pending) {
			path := op.pending[op.pendingIdx]
			op.pendingIdx++
			*out = appendValue(&op.outBuf, op.inputRow, path)
			return true, nil
		}
		// Emit the single Null-path row for an OPTIONAL MATCH with no path.
		if op.pendingNull {
			op.pendingNull = false
			*out = appendValue(&op.outBuf, op.inputRow, expr.Null)
			return true, nil
		}

		if op.inputEOS {
			return false, nil
		}

		// Pull next input row.
		inputRow, ok, err := nextRow(op.input, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.inputEOS = true
			return false, nil
		}

		cp := make(Row, len(inputRow))
		copy(cp, inputRow)
		op.inputRow = cp

		srcID, dstID, valid := extractEndpoints(cp, op.srcCol, op.dstCol)
		if !valid {
			if op.optional {
				op.pendingNull = true
			}
			continue
		}

		paths, handled, err := op.treeAllShortest(srcID, dstID, cp)
		if !handled {
			paths, err = op.bfsAllShortest(srcID, dstID)
		}
		if err != nil {
			return false, err
		}
		op.pending = paths
		op.pendingIdx = 0
		if len(paths) == 0 && op.optional {
			op.pendingNull = true
		}
	}
}

// bfsAllShortest finds all shortest paths from src to dst using
// level-synchronous BFS with a multi-predecessor map. When a whole-path
// predicate is fused (#1786) it instead runs an exhaustive search returning all
// shortest SATISFYING paths.
func (op *AllShortestPaths) bfsAllShortest(src, dst uint64) ([]expr.ListValue, error) {
	if op.elem != nil {
		return op.prunedAllShortest(src, dst, op.inputRow)
	}
	if op.pathPred != nil {
		return op.exhaustiveAllShortest(src, dst, op.inputRow, nil, op.pathPred)
	}
	if src == dst {
		if op.minHops == 0 {
			return []expr.ListValue{{expr.IntegerValue(int64(src))}}, nil
		}
		// minHops >= 1: enumerate all shortest non-trivial cycles back to src
		// (#1779). Plain BFS cannot close the cycle (src is marked at level 0).
		if op.dir == DirBoth {
			// UNDIRECTED cycles need the branch-collision method (#1785) for the
			// same reason as the single-path case: a node-keyed search misses the
			// shortest edge-simple cycle through the single-handle reverse-edge
			// trap.
			return op.bfsAllShortestCycleBranch(src)
		}
		return op.bfsAllShortestCycle(src)
	}
	return op.bfsAllShortestPair(src, dst)
}

// bfsAllShortestPair is the src != dst level-synchronous BFS of
// [AllShortestPaths.bfsAllShortest]. With element predicates configured
// (rmp #3315) [AllShortestPaths.aspExpand] admits only the arcs and nodes they
// accept, so the same BFS runs over the admitted subgraph.
func (op *AllShortestPaths) bfsAllShortestPair(src, dst uint64) ([]expr.ListValue, error) {
	// preds[nodeID] = all predecessor entries that reach nodeID at the shortest
	// BFS distance. dist[nodeID] = the BFS level at which nodeID was first
	// reached.
	preds := make(map[uint64][]aspPredEntry)
	dist := make(map[uint64]int)
	dist[src] = 0

	queue := []uint64{src}
	found := false
	foundLevel := -1

	for level := 1; len(queue) > 0; level++ {
		if err := op.ctx.Err(); err != nil {
			return nil, err
		}
		if found && level > foundLevel {
			break
		}
		if op.maxHops != shortestNoMaxHops && level > op.maxHops {
			break
		}

		var next []uint64
		for _, node := range queue {
			if op.dir != DirIn {
				ns, f := op.aspExpand(node, dist, preds, level, dst, true)
				if f {
					found = true
					foundLevel = level
				}
				next = append(next, ns...)
			}
			if op.dir != DirOut && op.revVerts != nil {
				ns, f := op.aspExpand(node, dist, preds, level, dst, false)
				if f {
					found = true
					foundLevel = level
				}
				next = append(next, ns...)
			}
		}
		queue = next
	}

	if !found || foundLevel < op.minHops {
		return nil, nil
	}

	return op.reconstructAll(preds, src, dst)
}

// exhArcs mirrors [ShortestPath.exhArcs]: every traversal arc out of node
// honouring op.dir, de-duplicated by stable handle.
func (op *AllShortestPaths) exhArcs(node uint64) []exhParc {
	var out []exhParc
	seen := map[uint64]struct{}{}
	scan := func(isFwd bool) {
		verts, edges := op.revVerts, op.revEdges
		if isFwd {
			verts, edges = op.fwdVerts, op.fwdEdges
		}
		pos, end := op.scanRun(verts, node)
		for ; pos < end; pos++ {
			if !op.passesTypeFilter(pos, isFwd) {
				continue
			}
			h := op.relHandle(pos, isFwd)
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			fwdPos, reversed := op.resolveFwdPos(aspPredEntry{rawPos: pos, fwd: isFwd})
			out = append(out, exhParc{neighbour: uint64(edges[pos]), handle: h, fwdPos: fwdPos, reversed: reversed})
		}
	}
	if op.dir != DirIn {
		scan(true)
	}
	if op.dir != DirOut && op.revVerts != nil {
		scan(false)
	}
	return out
}

// exhaustiveAllShortest returns EVERY shortest src->dst path that SATISFIES the
// fused whole-path predicate (#1786). It enumerates relationship-unique paths in
// non-decreasing length order; once a length L* yields at least one satisfying
// path, every satisfying path of that SAME length is collected and the search
// stops (longer paths cannot be shortest). Bounded by op.maxHops and honours
// op.ctx (#1780).
//
// f and pred follow [ShortestPath.exhaustiveShortestPath]: f, when non-nil,
// prunes the enumeration to the admitted subgraph and pred is the remaining
// whole-path conjuncts (rmp #3315).
func (op *AllShortestPaths) exhaustiveAllShortest(src, dst uint64, inputRow Row, f *elemFilter, pred func(Row) (bool, error)) ([]expr.ListValue, error) {
	var out []expr.ListValue

	if f != nil && !f.admitNode(src) {
		return nil, nil
	}
	if src == dst && op.minHops == 0 {
		cand := expr.ListValue{expr.IntegerValue(int64(src))}
		okPred, err := testPathCandidate(pred, inputRow, cand)
		if err != nil {
			return nil, err
		}
		if okPred {
			return []expr.ListValue{cand}, nil
		}
	}

	type partial struct {
		hops    []hop
		handles []uint64
		node    uint64
	}
	frontier := []partial{{node: src}}
	foundLen := -1

	// Same explicit resource budget as [ShortestPath.exhaustiveShortestPath]
	// (#1840): finite hop ceiling when unbounded, plus per-row and aggregate
	// edge-traversal caps. TCK-neutral (every conforming graph is far below).
	effMaxHops := op.maxHops
	if effMaxHops == shortestNoMaxHops {
		effMaxHops = defaultMaxUnboundedHops
	}
	const ctxCheckEvery = 1024
	iter := 0
	for level := 1; len(frontier) > 0; level++ {
		if level > effMaxHops {
			break
		}
		if foundLen != -1 && level > foundLen {
			break // already collected every satisfying path of the minimum length
		}
		var next []partial
		for _, pp := range frontier {
			for _, arc := range op.exhArcs(pp.node) {
				iter++
				op.totalEdgesTraversed++
				if iter > op.maxEdgesTraversed || op.totalEdgesTraversed > op.maxTotalEdgesTraversed {
					return nil, ErrVarLenCapExceeded
				}
				if iter&(ctxCheckEvery-1) == 0 {
					if err := op.ctx.Err(); err != nil {
						return nil, err
					}
				}
				if containsRel(pp.handles, arc.handle) {
					continue
				}
				h := hop{dstID: arc.neighbour, fwdPos: arc.fwdPos, reversed: arc.reversed}
				if f != nil && (!f.admitRel(pp.node, h, op.fwdHandles) || !f.admitNode(arc.neighbour)) {
					continue // outside the subgraph the element predicates admit
				}
				nh := make([]hop, len(pp.hops)+1)
				copy(nh, pp.hops)
				nh[len(pp.hops)] = h
				nhandles := make([]uint64, len(pp.handles)+1)
				copy(nhandles, pp.handles)
				nhandles[len(pp.handles)] = arc.handle
				if arc.neighbour == dst && level >= op.minHops {
					cand := buildHopList(src, nh, op.fwdHandles)
					okPred, err := testPathCandidate(pred, inputRow, cand)
					if err != nil {
						return nil, err
					}
					if okPred {
						foundLen = level
						out = append(out, cand)
					}
				}
				// Only keep expanding while a shorter satisfying length is still
				// possible.
				if foundLen == -1 {
					next = append(next, partial{node: arc.neighbour, hops: nh, handles: nhandles})
				}
			}
		}
		if foundLen != -1 {
			break
		}
		frontier = next
	}
	return out, nil
}

// aspExpand expands edges of node at the given BFS level. isFwd selects forward
// vs reverse adjacency.
// scanRun is [ShortestPath.scanRun] for this operator: the half-open slot range
// of node's adjacency run, with the run's whole length charged to this
// operator's storage-access counter in one add. The exactness argument and the
// treatment of type-filtered slots are identical and are documented there.
func (op *AllShortestPaths) scanRun(verts []uint64, node uint64) (pos, end uint64) {
	if node+1 >= uint64(len(verts)) {
		return 0, 0
	}
	pos, end = verts[node], verts[node+1]
	op.slotsRead += int64(end - pos)
	return pos, end
}

func (op *AllShortestPaths) aspExpand(node uint64, dist map[uint64]int, preds map[uint64][]aspPredEntry, level int, dst uint64, isFwd bool) (newNodes []uint64, found bool) {
	verts, edges := op.revVerts, op.revEdges
	if isFwd {
		verts, edges = op.fwdVerts, op.fwdEdges
	}
	pos, end := op.scanRun(verts, node)
	for ; pos < end; pos++ {
		if !op.passesTypeFilter(pos, isFwd) {
			continue
		}
		neighbour := uint64(edges[pos])
		existingDist, visited := dist[neighbour]
		if visited && existingDist < level {
			continue // reached at a shorter distance; not on any shortest path through here
		}
		if op.elem != nil && !op.admitArc(node, neighbour, pos, isFwd) {
			continue
		}
		if !visited {
			dist[neighbour] = level
			newNodes = append(newNodes, neighbour)
		}
		preds[neighbour] = append(preds[neighbour], aspPredEntry{parent: node, rawPos: pos, fwd: isFwd})
		if neighbour == dst {
			found = true
		}
	}
	return newNodes, found
}

// reconstructAll reconstructs all shortest paths via a stack walk over the
// predecessor map, walking backwards from dst to src. The number of shortest
// paths can be exponential in a dense/layered graph, so the walk checks
// op.ctx periodically and aborts with the context error rather than running
// unbounded — openCypher requires returning ALL shortest paths, but a deadline
// or cancellation must still interrupt the enumeration (#1780).
func (op *AllShortestPaths) reconstructAll(preds map[uint64][]aspPredEntry, src, dst uint64) ([]expr.ListValue, error) {
	type frame struct {
		partial []hop // hops collected so far, in reverse order (dst→src)
		node    uint64
	}

	var paths []expr.ListValue
	stack := []frame{{node: dst}}

	const ctxCheckEvery = 1024
	iter := 0
	for len(stack) > 0 {
		iter++
		if iter&(ctxCheckEvery-1) == 0 {
			if err := op.ctx.Err(); err != nil {
				return nil, err
			}
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if top.node == src {
			// Reverse partial (dst→src) into src→dst order.
			hops := make([]hop, len(top.partial))
			for i := range top.partial {
				hops[i] = top.partial[len(top.partial)-1-i]
			}
			paths = append(paths, buildHopList(src, hops, op.fwdHandles))
			continue
		}

		for _, entry := range preds[top.node] {
			fwdPos, reversed := op.resolveFwdPos(entry)
			newPartial := make([]hop, len(top.partial)+1)
			copy(newPartial, top.partial)
			newPartial[len(top.partial)] = hop{dstID: top.node, fwdPos: fwdPos, reversed: reversed}
			stack = append(stack, frame{node: entry.parent, partial: newPartial})
		}
	}
	return paths, nil
}

// bfsAllShortestCycle enumerates every shortest non-trivial closed trail from
// src back to src (hop count >= 1), honouring relationship-uniqueness. Like the
// single-cycle case (#1779), src is NOT a discovery target in the
// multi-predecessor map; every edge whose head is src is a candidate closing
// edge. The minimum closing level L* fixes the cycle length; all closing edges
// found at level L* — combined with all shortest src->m prefixes — yield the
// complete set. Each reconstructed path is checked for relationship-uniqueness
// (a per-path relationship-id set); this only ever rejects a 2-cycle that
// reuses the same physical edge, but is coded generally so the edge-simplicity
// invariant is explicit.
func (op *AllShortestPaths) bfsAllShortestCycle(src uint64) ([]expr.ListValue, error) {
	if op.maxHops < 1 {
		return nil, nil // a cycle has a relationship
	}
	// preds[node] = all predecessor entries reaching node at its shortest BFS
	// distance from src (src excluded). dist[node] = that shortest distance.
	preds := make(map[uint64][]aspPredEntry)
	dist := make(map[uint64]int)

	// closings = the predecessor entries of src itself (edges m->src) recorded
	// at the minimum closing level. closeLevel is that level (== L*).
	var closings []aspPredEntry
	closeLevel := -1

	expand := func(node uint64, level int) []uint64 {
		var next []uint64
		scan := func(isFwd bool) {
			verts, edges := op.revVerts, op.revEdges
			if isFwd {
				verts, edges = op.fwdVerts, op.fwdEdges
			}
			pos, end := op.scanRun(verts, node)
			for ; pos < end; pos++ {
				if !op.passesTypeFilter(pos, isFwd) {
					continue
				}
				neighbour := uint64(edges[pos])
				if op.elem != nil && !op.admitArc(node, neighbour, pos, isFwd) {
					continue // outside the subgraph the element predicates admit
				}
				if neighbour == src {
					// Closing edge back to src. Record every such edge found at
					// the minimum closing level (later levels are longer cycles
					// and are discarded).
					if closeLevel == -1 {
						closeLevel = level
					}
					if level == closeLevel {
						closings = append(closings, aspPredEntry{parent: node, rawPos: pos, fwd: isFwd})
					}
					continue
				}
				existingDist, visited := dist[neighbour]
				if visited && existingDist < level {
					continue
				}
				if !visited {
					dist[neighbour] = level
					next = append(next, neighbour)
				}
				preds[neighbour] = append(preds[neighbour], aspPredEntry{parent: node, rawPos: pos, fwd: isFwd})
			}
		}
		if op.dir != DirIn {
			scan(true)
		}
		if op.dir != DirOut && op.revVerts != nil {
			scan(false)
		}
		return next
	}

	// Level-1 seeding from src (a self-loop closes at length 1).
	queue := expand(src, 1)
	for level := 2; len(queue) > 0; level++ {
		if err := op.ctx.Err(); err != nil {
			return nil, err
		}
		// Stop once we have started a level beyond the closing level: no longer
		// cycle can be shortest.
		if closeLevel != -1 && level > closeLevel {
			break
		}
		if op.maxHops != shortestNoMaxHops && level > op.maxHops {
			break
		}
		var next []uint64
		for _, node := range queue {
			next = append(next, expand(node, level)...)
		}
		queue = next
	}

	if closeLevel == -1 || closeLevel < op.minHops {
		return nil, nil
	}

	return op.reconstructAllCycles(preds, src, closings)
}

// reconstructAllCycles enumerates every shortest cycle: for each closing edge
// m->src, every shortest src->m prefix is reconstructed (via the
// multi-predecessor DAG) and the closing edge appended. Paths that repeat a
// relationship id are rejected (the edge-simplicity guard). It honours
// op.ctx periodically like [reconstructAll] (#1780).
func (op *AllShortestPaths) reconstructAllCycles(preds map[uint64][]aspPredEntry, src uint64, closings []aspPredEntry) ([]expr.ListValue, error) {
	type frame struct {
		partial []hop    // hops collected so far, in reverse order (src-side end → closing-side)
		usedRel []uint64 // relationship ids already on this partial (edge-simplicity)
		node    uint64
	}

	var paths []expr.ListValue
	const ctxCheckEvery = 1024
	iter := 0

	for _, ce := range closings {
		closeFwd, closeRev := op.resolveFwdPos(ce)
		// Seed the walk at the closing edge's tail (m), with the closing hop
		// m->src already placed as the last hop. The edge-simplicity set keys on
		// the stable per-edge handle (op.relHandle) so an undirected/
		// anti-parallel edge re-traversed in the opposite direction is rejected
		// even though its two arcs occupy different CSR positions.
		stack := []frame{{
			node:    ce.parent,
			partial: []hop{{dstID: src, fwdPos: closeFwd, reversed: closeRev}},
			usedRel: []uint64{op.relHandle(ce.rawPos, ce.fwd)},
		}}
		for len(stack) > 0 {
			iter++
			if iter&(ctxCheckEvery-1) == 0 {
				if err := op.ctx.Err(); err != nil {
					return nil, err
				}
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]

			if top.node == src {
				// Reverse partial (closing-end → src) into src→...→src order.
				hops := make([]hop, len(top.partial))
				for i := range top.partial {
					hops[i] = top.partial[len(top.partial)-1-i]
				}
				paths = append(paths, buildHopList(src, hops, op.fwdHandles))
				continue
			}

			for _, entry := range preds[top.node] {
				fwdPos, reversed := op.resolveFwdPos(entry)
				h := op.relHandle(entry.rawPos, entry.fwd)
				// Edge-simplicity: reject reuse of an already-traversed
				// relationship (only fires for 2-cycles in practice).
				if containsRel(top.usedRel, h) {
					continue
				}
				newPartial := make([]hop, len(top.partial)+1)
				copy(newPartial, top.partial)
				newPartial[len(top.partial)] = hop{dstID: top.node, fwdPos: fwdPos, reversed: reversed}
				newUsed := make([]uint64, len(top.usedRel)+1)
				copy(newUsed, top.usedRel)
				newUsed[len(top.usedRel)] = h
				stack = append(stack, frame{node: entry.parent, partial: newPartial, usedRel: newUsed})
			}
		}
	}
	return paths, nil
}

// branchArcs mirrors [ShortestPath.branchArcs]: every distinct undirected arc
// out of node, de-duplicated by stable handle, with each arc's
// handle-disambiguated forward position and traversal orientation resolved.
func (op *AllShortestPaths) branchArcs(node uint64, seen map[uint64]struct{}) []scanArc {
	var out []scanArc
	scan := func(isFwd bool) {
		verts, edges := op.revVerts, op.revEdges
		if isFwd {
			verts, edges = op.fwdVerts, op.fwdEdges
		}
		pos, end := op.scanRun(verts, node)
		for ; pos < end; pos++ {
			if !op.passesTypeFilter(pos, isFwd) {
				continue
			}
			h := op.relHandle(pos, isFwd)
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			if op.elem != nil && !op.admitArc(node, uint64(edges[pos]), pos, isFwd) {
				continue // outside the subgraph the element predicates admit
			}
			fwdPos, reversed := op.resolveFwdPos(aspPredEntry{rawPos: pos, fwd: isFwd})
			out = append(out, scanArc{neighbour: uint64(edges[pos]), handle: h, fwdPos: fwdPos, reversed: reversed})
		}
	}
	scan(true)
	if op.revVerts != nil {
		scan(false)
	}
	return out
}

// hopForTraversal mirrors [ShortestPath.hopForTraversal]: the hydration-correct
// resolution of a from->to traversal of the edge with handle h.
func (op *AllShortestPaths) hopForTraversal(from, to, h uint64) hop {
	if from+1 < uint64(len(op.fwdVerts)) {
		for pos := op.fwdVerts[from]; pos < op.fwdVerts[from+1]; pos++ {
			if uint64(op.fwdEdges[pos]) == to && op.relHandle(pos, true) == h {
				return hop{dstID: to, fwdPos: pos, reversed: false}
			}
		}
	}
	if to+1 < uint64(len(op.fwdVerts)) {
		for pos := op.fwdVerts[to]; pos < op.fwdVerts[to+1]; pos++ {
			if uint64(op.fwdEdges[pos]) == from && op.relHandle(pos, true) == h {
				return hop{dstID: to, fwdPos: pos, reversed: true}
			}
		}
	}
	return hop{dstID: to, fwdPos: h, reversed: false}
}

// cycleStep is one node+handle step of a reconstructed undirected cycle, used by
// the all-shortest enumeration before each step is resolved into a
// hydration-correct hop.
type cycleStep struct {
	from, to uint64
	handle   uint64
}

// bfsAllShortestCycleBranch enumerates EVERY shortest undirected edge-simple
// cycle through src (#1785), the all-shortest companion to
// [ShortestPath.bfsShortestCycleBranch]. It runs a multi-predecessor
// branch-collision BFS: each node records every shortest BFS-tree arm reaching
// it (apreds) and the SET of branch tags those arms carry. A non-tree arc
// e=(u,v) with a branch tag on the u-side different from one on the v-side
// witnesses a cycle of length dist[u]+dist[v]+1. The minimum witnessed length
// L* fixes the cycle length; every witness at L* is expanded into all shortest
// src->u and src->v arms whose tags differ, and each (arm1, e, reverse(arm2))
// triple is emitted iff the two arms are NODE- and EDGE-disjoint (the
// single-predecessor branch guarantee does not survive a multi-pred DAG, so
// disjointness is checked explicitly). Results are de-duplicated by the ordered
// handle sequence so a cycle produced twice by different arm routings collapses,
// while the two opposite traversal orientations of one undirected cycle — which
// have distinct ordered sequences — are correctly kept as distinct paths.
func (op *AllShortestPaths) bfsAllShortestCycleBranch(src uint64) ([]expr.ListValue, error) {
	dist := map[uint64]int{src: 0}
	apreds := map[uint64][]branchPred{}            // all shortest tree predecessors per node
	branchTags := map[uint64]map[uint64]struct{}{} // branch tag set per node

	tagsOf := func(node uint64) map[uint64]struct{} {
		if node == src {
			return map[uint64]struct{}{srcBranchSentinel: {}}
		}
		return branchTags[node]
	}
	disjointTags := func(a, b uint64) bool {
		ta, tb := tagsOf(a), tagsOf(b)
		// True iff there exists a tag in ta and a tag in tb that differ — i.e.
		// the witness can be closed by SOME pair of differently-tagged arms.
		for x := range ta {
			for y := range tb {
				if x != y {
					return true
				}
			}
		}
		return false
	}

	// Witnesses, self-loops and distinct-parallel pairs collected at their level.
	type witness struct {
		u, v uint64
		arc  scanArc
		l    int
	}
	var witnesses []witness
	type loopW struct{ arc scanArc }
	var selfLoops []loopW
	// bundles groups the level-1 arcs by neighbour, in discovery order: a
	// bundle of k >= 2 distinct relationships between src and m closes
	// k*(k-1) ordered 2-cycles, one per ordered pair of distinct arcs (#3323).
	var bundles [][]scanArc
	bundleOf := map[uint64]int{}

	bestLen := -1
	consider := func(w witness) {
		if bestLen == -1 || w.l < bestLen {
			bestLen = w.l
		}
		witnesses = append(witnesses, w)
	}

	// Level-1 seeding from src.
	seedSeen := map[uint64]struct{}{}
	var frontier []uint64
	for _, arc := range op.branchArcs(src, seedSeen) {
		if arc.neighbour == src {
			selfLoops = append(selfLoops, loopW{arc: arc})
			if bestLen == -1 || 1 < bestLen {
				bestLen = 1
			}
			continue
		}
		if b, ok := bundleOf[arc.neighbour]; ok {
			bundles[b] = append(bundles[b], arc)
			if bestLen == -1 || 2 < bestLen {
				bestLen = 2
			}
			continue
		}
		bundleOf[arc.neighbour] = len(bundles)
		bundles = append(bundles, []scanArc{arc})
		dist[arc.neighbour] = 1
		branchTags[arc.neighbour] = map[uint64]struct{}{arc.handle: {}}
		apreds[arc.neighbour] = []branchPred{{parent: src, arc: arc}}
		frontier = append(frontier, arc.neighbour)
	}

	// Level >= 1 BFS, recording all shortest arms and every branch collision.
	for level := 1; len(frontier) > 0; level++ {
		if err := op.ctx.Err(); err != nil {
			return nil, err
		}
		if op.maxHops != shortestNoMaxHops && level >= op.maxHops {
			break
		}
		var next []uint64
		discovered := map[uint64]struct{}{}
		for _, u := range frontier {
			seen := map[uint64]struct{}{}
			for _, arc := range op.branchArcs(u, seen) {
				v := arc.neighbour
				vDist, disc := dist[v]
				if !disc {
					// First discovery of v at level+1.
					dist[v] = level + 1
					branchTags[v] = map[uint64]struct{}{}
					for t := range tagsOf(u) {
						branchTags[v][t] = struct{}{}
					}
					apreds[v] = []branchPred{{parent: u, arc: arc}}
					discovered[v] = struct{}{}
					next = append(next, v)
					continue
				}
				if vDist == level+1 {
					// Another shortest tree arm to v at the same level: merge.
					apreds[v] = append(apreds[v], branchPred{parent: u, arc: arc})
					for t := range tagsOf(u) {
						branchTags[v][t] = struct{}{}
					}
					continue
				}
				if v == src {
					continue // closing arc into src: covered by seeding cases
				}
				if vDist == 0 {
					continue
				}
				// Non-tree arc u->v (v at level <= u). Branch collision witness.
				if disjointTags(u, v) {
					consider(witness{u: u, v: v, arc: arc, l: dist[u] + dist[v] + 1})
				}
			}
		}
		// Stop once no shorter cycle can still appear.
		if bestLen != -1 && 2*(level+1)-1 >= bestLen {
			break
		}
		frontier = next
	}

	// As in [ShortestPath.bfsShortestCycleBranch], a witness may close a cycle
	// longer than maxHops; then no cycle within the bound exists.
	if bestLen == -1 || bestLen < op.minHops || (op.maxHops != shortestNoMaxHops && bestLen > op.maxHops) {
		return nil, nil
	}

	// Assemble all shortest cycles of length bestLen, de-duplicated by ordered
	// handle sequence.
	var out []expr.ListValue
	seenSeq := map[string]struct{}{}
	emit := func(steps []cycleStep) {
		key := cycleKey(steps)
		if _, dup := seenSeq[key]; dup {
			return
		}
		seenSeq[key] = struct{}{}
		hops := make([]hop, len(steps))
		for i, s := range steps {
			hops[i] = op.hopForTraversal(s.from, s.to, s.handle)
		}
		out = append(out, buildHopList(src, hops, op.fwdHandles))
	}

	const ctxCheckEvery = 1024
	iter := 0
	checkCtx := func() error {
		iter++
		if iter&(ctxCheckEvery-1) == 0 {
			return op.ctx.Err()
		}
		return nil
	}

	switch bestLen {
	case 1:
		for _, sl := range selfLoops {
			if err := checkCtx(); err != nil {
				return nil, err
			}
			emit([]cycleStep{{from: src, to: src, handle: sl.arc.handle}})
		}
	case 2:
		for _, bundle := range bundles {
			m := bundle[0].neighbour
			// Every ordered pair of distinct relationships between src and m:
			// src-(hi)-m-(hj)-src for i != j, both orientations included.
			for i := range bundle {
				for j := range bundle {
					if i == j {
						continue
					}
					if err := checkCtx(); err != nil {
						return nil, err
					}
					emit([]cycleStep{{src, m, bundle[i].handle}, {m, src, bundle[j].handle}})
				}
			}
		}
	default:
		for _, w := range witnesses {
			if w.l != bestLen {
				continue
			}
			armsU := op.enumerateArms(apreds, src, w.u)
			armsV := op.enumerateArms(apreds, src, w.v)
			for _, au := range armsU {
				for _, av := range armsV {
					if err := checkCtx(); err != nil {
						return nil, err
					}
					steps, ok := assembleCycleSteps(au, av, w)
					if !ok {
						continue
					}
					emit(steps)
				}
			}
		}
	}
	return out, nil
}

// arm is one shortest src->endpoint path as an ordered node+handle sequence
// (src-forward order), plus the sets used to test cycle disjointness.
type arm struct {
	nodes   map[uint64]struct{} // intermediate + endpoint nodes (src excluded)
	handles map[uint64]struct{} // edge handles on the arm
	steps   []cycleStep         // src -> … -> endpoint
}

// enumerateArms returns every shortest src->target path through the
// multi-predecessor DAG as a node+handle sequence in src-forward order.
func (op *AllShortestPaths) enumerateArms(apreds map[uint64][]branchPred, src, target uint64) []arm {
	if target == src {
		return []arm{{nodes: map[uint64]struct{}{}, handles: map[uint64]struct{}{}}}
	}
	type frame struct {
		steps []cycleStep // collected child->parent order (reversed on completion)
		node  uint64
	}
	var arms []arm
	stack := []frame{{node: target}}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if top.node == src {
			// Reverse child->parent order into src-forward order.
			n := len(top.steps)
			steps := make([]cycleStep, n)
			nodes := make(map[uint64]struct{}, n)
			handles := make(map[uint64]struct{}, n)
			for i := 0; i < n; i++ {
				s := top.steps[n-1-i]
				steps[i] = s
				if s.to != src {
					nodes[s.to] = struct{}{}
				}
				handles[s.handle] = struct{}{}
			}
			arms = append(arms, arm{steps: steps, nodes: nodes, handles: handles})
			continue
		}
		for _, pe := range apreds[top.node] {
			ns := make([]cycleStep, len(top.steps)+1)
			copy(ns, top.steps)
			// Tree arc parent->child; the arm step is parent->child (from src side).
			ns[len(top.steps)] = cycleStep{from: pe.parent, to: top.node, handle: pe.arc.handle}
			stack = append(stack, frame{node: pe.parent, steps: ns})
		}
	}
	return arms
}

// assembleCycleSteps joins arm1 (src->u), the witness edge u->v, and the
// reverse of arm2 (src->v traversed v->src) into one ordered cycle step
// sequence, returning ok=false when the two arms are not node/edge-disjoint or
// when the joining edge is already on an arm (so the cycle would not be
// edge-simple).
func assembleCycleSteps(au, av arm, w struct {
	u, v uint64
	arc  scanArc
	l    int
}) ([]cycleStep, bool) {
	// Arms must share no intermediate node.
	for n := range au.nodes {
		if n == w.u {
			continue // u is au's endpoint, shared only there
		}
		if _, ok := av.nodes[n]; ok {
			return nil, false
		}
	}
	// v must not lie on arm1 (other than as a node strictly inside), and u must
	// not lie on arm2.
	if _, ok := au.nodes[w.v]; ok {
		return nil, false
	}
	if _, ok := av.nodes[w.u]; ok {
		return nil, false
	}
	// Arms must share no edge, and neither may contain the joining edge.
	for h := range au.handles {
		if _, ok := av.handles[h]; ok {
			return nil, false
		}
	}
	if _, ok := au.handles[w.arc.handle]; ok {
		return nil, false
	}
	if _, ok := av.handles[w.arc.handle]; ok {
		return nil, false
	}

	steps := make([]cycleStep, 0, len(au.steps)+1+len(av.steps))
	steps = append(steps, au.steps...)
	steps = append(steps, cycleStep{from: w.u, to: w.v, handle: w.arc.handle})
	// Arm 2 reversed: walk av.steps from endpoint back toward src (v -> … -> src).
	for i := len(av.steps) - 1; i >= 0; i-- {
		s := av.steps[i]
		steps = append(steps, cycleStep{from: s.to, to: s.from, handle: s.handle})
	}
	return steps, true
}

// cycleKey is the canonical de-dup key for an ordered cycle: the ordered handle
// sequence. Two opposite traversal orientations have distinct sequences and are
// kept distinct; the same oriented cycle produced by different routings collapses.
func cycleKey(steps []cycleStep) string {
	b := make([]byte, 0, len(steps)*8)
	for _, s := range steps {
		h := s.handle
		for i := 0; i < 8; i++ {
			b = append(b, byte(h))
			h >>= 8
		}
	}
	return string(b)
}

// relHandle mirrors [ShortestPath.relHandle]: the stable per-edge identity used
// for the cycle edge-simplicity set.
func (op *AllShortestPaths) relHandle(pos uint64, isFwd bool) uint64 {
	if isFwd {
		if op.fwdHandles != nil && pos < uint64(len(op.fwdHandles)) {
			return op.fwdHandles[pos]
		}
		return pos
	}
	if op.revHandles != nil && pos < uint64(len(op.revHandles)) {
		return op.revHandles[pos]
	}
	return op.resolvedFwdPosOrSelf(pos)
}

// containsRel reports whether relationship id r is already present in rs.
func containsRel(rs []uint64, r uint64) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}

// passesTypeFilter mirrors [ShortestPath.passesTypeFilter], including the
// resolution-status distinction that fixed rmp #2236 — this operator carried the
// same ambiguous sentinel and therefore the same wrong answer.
func (op *AllShortestPaths) passesTypeFilter(pos uint64, isFwd bool) bool {
	if op.edgeType == "" {
		return true
	}
	fwdPos := pos
	if !isFwd {
		resolved, known := op.resolveFwdPosKnown(pos)
		if !known {
			return true
		}
		fwdPos = resolved
	}
	return op.admit.Fwd(fwdPos)
}

// resolveFwdPos mirrors [ShortestPath.resolveFwdPos].
func (op *AllShortestPaths) resolveFwdPos(e aspPredEntry) (fwdPos uint64, reversed bool) {
	if e.fwd {
		return e.rawPos, false
	}
	return op.resolvedFwdPosOrSelf(e.rawPos), true
}

// resolvedFwdPosOrSelf mirrors [ShortestPath.resolvedFwdPosOrSelf].
func (op *AllShortestPaths) resolvedFwdPosOrSelf(revPos uint64) uint64 {
	pos, _ := op.resolveFwdPosKnown(revPos)
	return pos
}

// resolveFwdPosKnown mirrors [ShortestPath.resolveFwdPosKnown], and exists for
// the same reason: no sentinel drawn from the position space can distinguish a
// mapping that resolved to the same index from one that did not resolve.
func (op *AllShortestPaths) resolveFwdPosKnown(revPos uint64) (uint64, bool) {
	if op.revToFwd != nil && revPos < uint64(len(op.revToFwd)) {
		if mapped := op.revToFwd[revPos]; mapped != unresolvedFwdPos {
			return mapped, true
		}
	}
	return revPos, false
}

// storageAccesses reports the relationship slots this operator's searches
// actually read, on the same definition and with the same one-add-per-run charge
// as [ShortestPath.storageAccesses]; read that for the exactness argument, for
// why a type-filtered slot is charged, and for why
// [AllShortestPaths.totalEdgesTraversed] is not added in.
//
// This operator's search is NOT the two-sided one. Level-synchronous BFS with a
// multi-predecessor map is what allShortestPaths needs and what
// shortest_path_bidir.go's file comment says the two-sided search is deliberately
// not applied to, so the four scanning sites here are
// [AllShortestPaths.aspExpand], the DirOut/DirIn cycle search's scan
// ([AllShortestPaths.bfsAllShortestCycle]), [AllShortestPaths.branchArcs] for the
// DirBoth cycle search, and [AllShortestPaths.exhArcs] for the exhaustive
// path-predicate search.
//
// Its rows are a particularly bad estimator of the number, in both directions: a
// fan of N mids all reaching dst emits N rows for a walk of 2N slots, and a fan
// of N mids of which one reaches dst emits ONE row for a walk of N+1. Neither is
// the row count.
//
// Outside the figure, as for [ShortestPath.storageAccesses]:
// [AllShortestPaths.hopForTraversal]'s reconstruction-time position recovery, and
// buildRevToFwd's index build in Init (memoised across re-Inits; see
// [revToFwdMemo]).
func (op *AllShortestPaths) storageAccesses() int64 { return op.slotsRead }

// Close closes the input operator.
func (op *AllShortestPaths) Close() error {
	op.pending = nil
	op.outBuf = nil
	op.anchor.release()
	return op.input.Close()
}

// ─────────────────────────────────────────────────────────────────────────────
// Shared helpers
// ─────────────────────────────────────────────────────────────────────────────

// extractEndpoints reads the source and destination NodeIDs from a row. Both
// the raw IntegerValue (in-pipeline encoding) and an upgraded NodeValue (after
// a WITH projection) are accepted, mirroring [VarLengthExpand]'s source-column
// handling.
func extractEndpoints(row Row, srcCol, dstCol int) (src, dst uint64, valid bool) {
	if srcCol >= len(row) || dstCol >= len(row) {
		return 0, 0, false
	}
	s, ok1 := nodeIDFromValue(row[srcCol])
	d, ok2 := nodeIDFromValue(row[dstCol])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return uint64(s), uint64(d), true
}

// buildHopList builds the flat alternating list
// [srcID, fwdPos0, dst0, dir0, …] (stride [VLEHopStride]) from a src node and
// its src→dst-ordered hops. A zero-hop path yields [srcID] (1 element).
func buildHopList(src uint64, hops []hop, handles []uint64) expr.ListValue {
	lv := make(expr.ListValue, 1+VLEHopStride*len(hops))
	lv[0] = expr.IntegerValue(int64(src))
	for i, h := range hops {
		dir := VLEDirForward
		if h.reversed {
			dir = VLEDirReverse
		}
		// The EMITTED identity is the stable handle, not the forward position
		// (rmp #2317); the position stays internal to this Init.
		lv[1+VLEHopStride*i] = expr.IntegerValue(int64(emittedHopID(handles, h.fwdPos)))
		lv[2+VLEHopStride*i] = expr.IntegerValue(int64(h.dstID))
		lv[3+VLEHopStride*i] = expr.IntegerValue(int64(dir))
	}
	return lv
}

// appendValue writes inputRow followed by val into the reusable buffer *buf and
// returns the resulting row slice.
func appendValue(buf *[]expr.Value, inputRow Row, val expr.Value) Row {
	need := len(inputRow) + 1
	if cap(*buf) < need {
		*buf = make([]expr.Value, need)
	}
	*buf = (*buf)[:need]
	copy(*buf, inputRow)
	(*buf)[len(inputRow)] = val
	return *buf
}

// emittedHopID is the relationship identity a hop list carries for a forward
// position, agreeing bit-for-bit with [Expand.emittedEdgeID] (rmp #2317). A
// synthetic position with no forward slot keeps its position, which is unique
// within one Init.
func emittedHopID(handles []uint64, fwdPos uint64) uint64 {
	if fwdPos < uint64(len(handles)) {
		return handles[fwdPos]
	}
	return fwdPos
}
