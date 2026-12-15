package cypher

// label_intersect_plan.go — set-at-a-time multi-label conjunction via Roaring
// bitmap intersection (#2133, planner increment R2-P2 of
// docs/design-bitmap-intersection.md).
//
// A multi-label node pattern lowers to a NodeByLabelScan on one label plus a
// residual LabelPredicate Filter re-checking the rest, per row:
//
//	MATCH (n:LabA:LabB)  →  Selection[LabelPredicate(n, [LabB])]
//	                          └─ NodeByLabelScan[LabA]
//
// The shipped min-label peephole (#2077) re-anchors that scan on the smallest
// label, which is optimal when one label is small and POWERLESS when both are
// large and their intersection is tiny — the selective case users actually write.
// Measured on |LabA| = |LabB| = 100 000 with |LabA ∩ LabB| = 100: 18.01 ms and
// 99 821 allocations to return 100 rows, because the engine materialises ~100 000
// rows to produce 100.
//
// GoGraph stores labels as Roaring bitmaps, so the conjunction is a set
// operation: one k-way AND yields exactly the 100 matching NodeIDs for 2.215 µs
// and 17 allocations. This peephole turns that existing data structure into a
// planner access path — replacing BOTH the scan and the residual Filter, since the
// intersected bitmap already encodes the conjunction.
//
// Neither Neo4j nor Memgraph does this: Neo4j's LOOKUP index gives a token scan
// then filters, and Memgraph's ScanAllByLabel then filters.
//
// # Why the residual Filter may be DROPPED (design §5)
//
// Because the label index is authoritative, which was established by measurement
// rather than assumed: it is maintained on BOTH delete and relabel (|L1 ∩ L2|
// goes 3 → 2 on RemoveNode, 2 → 1 on RemoveNodeLabel). So the bitmap decides
// label membership AND liveness, and the residual LabelPredicate re-checks
// nothing the bitmap has not already decided. Dropping it is precisely what turns
// 99 821 allocations into 17 — the win is the rows never materialised.
//
// This adds NO exposure: a plain single-label MATCH (n:L) already materialises
// its bitmap in Init and iterates it with no residual filter at all, so the
// conjunction inherits the existing contract rather than widening it.
//
// # Guards
//
//   - EXACT counts only, via the same labelCardinalityEstimate + planStaysDefault
//     trustworthiness veto the min-label peephole uses (#2076). A nil or opaque
//     resolver fails closed to today's plan.
//   - EXACT gate. roaring64.AndCardinality computes the true intersection size
//     WITHOUT materialising and WITHOUT allocating (measured 424 ns, 0 allocs), so
//     the decision is exact-or-veto with no new statistic.
//   - SMALLEST-FIRST ordering. label.Index.Intersect clones the FIRST bitmap, so
//     the AND is ordered by ascending exact cardinality: measured 6.0× faster and
//     7.5× lighter than largest-first (§4). The AND is commutative, so the answer
//     is unchanged.
//   - INDEX-SEEK precedence. Like #2077 this recognises only a bare
//     LabelPredicate Selection, and it is invoked after the equality and key-set
//     seeks, so a more selective property seek always wins.
//   - VETO FALLS THROUGH to #2077, never to something worse: the min-label
//     peephole is deliberately left in place as the fallback that makes "never
//     worse than today" true by construction.
//
// # Gating
//
// Behind EngineOptions.DisableBitmapIntersection → Engine.bitmapIntersectEnabled
// → buildOpts.bitmapIntersectEnabled (default ENABLED), a SEPARATE knob from
// DisableMinLabelScan so the differential can vary exactly one thing.

import (
	"context"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// labelIntersectBuildCount counts how many times the planner has answered a
// multi-label conjunction by intersecting bitmaps. It is a diagnostic seam read
// only by the in-package differential test, so a green test cannot mean "the
// path never fired". Process-global and monotonic; tests snapshot it around a
// query rather than resetting it.
var labelIntersectBuildCount atomic.Uint64

// # How the gate was arrived at
//
// The first cut carried a tuned selectivity ceiling (50% of the smallest label).
// Two measurements killed it and produced the rule that replaced it.
//
// First, the ceiling declined cases the cost model says must be served:
// `MATCH (n:LabA:LabB:Tiny)` with Tiny ⊆ LabA has an intersection EQUAL to the
// smallest label, and a ratio gate vetoed it. So a ratio was the wrong shape of
// condition.
//
// Second — and this is what fixed it — removing the ceiling entirely made the
// peephole pre-empt the COLUMNAR filter chain on shapes where it had nothing to
// win. `MATCH (n:Nested:Big)` with Nested ⊂ Big is served today by a
// ColumnarFilter over a 10-row scan; the intersection also yields 10 rows, so it
// removes no rows at all and merely costs the caller column-major execution.
//
// The honest boundary is therefore a STRICT reduction in ROWS SCANNED:
// |L₁ ∩ … ∩ L_k| < min|Lᵢ|. It is exactly symmetric with the rule the columnar
// recogniser already applies to the min-label re-anchor — "columnar execution
// only removes a constant factor from each scanned row, so it must never pre-empt
// the re-anchor" (api.go) — which says a rewrite may pre-empt another only when it
// removes ROWS rather than a constant factor per row. Applied to the intersection
// that same rule sometimes cuts AGAINST it, and the gate now says so instead of
// assuming the newest peephole always wins.
//
// The count is exact and free (AndCardinality: 424 ns, zero allocations), so the
// condition is decidable without materialising anything. The EXACTNESS veto is
// retained alongside it: every participating label's cardinality must be an exact
// count (planStaysDefault, #2076), the shape must match, and at least two labels
// must participate. Every veto falls through to the shipped min-label plan.

// labelCandidate is one participating label with its exact live cardinality and
// the tie-break keys that make the ordering total.
type labelCandidate struct {
	name    string
	id      uint32
	count   int64
	synIdx  int // position in the written pattern, the final tie-break
	hasID   bool
	ordered bool // set once the candidate has been placed, for readability in tests
}

// labelCandidateLess is the total order the AND is built in: ascending exact
// cardinality, then label id, then written position. Being a plain function rather
// than a closure is what keeps the sort allocation-free.
func labelCandidateLess(a, b labelCandidate) bool {
	if a.count != b.count {
		return a.count < b.count
	}
	if a.hasID != b.hasID {
		return a.hasID
	}
	if a.id != b.id {
		return a.id < b.id
	}
	return a.synIdx < b.synIdx
}

// pickLabelIntersection is the pure planner decision: it recognises the same
// bare-multi-label-LabelPredicate Selection shape pickMinLabel does, and returns
// the participating labels ordered SMALLEST-FIRST when the intersection should be
// served set-at-a-time.
//
// ok is false — meaning "fall through to the min-label peephole and then the
// default plan" — when the shape does not match, when fewer than two labels
// participate, when any cardinality is untrustworthy, or when the exact
// intersection is not selective enough to justify the path.
func pickLabelIntersection(
	sel *ir.Selection,
	labelSrc labelResolverIface,
	bmSrc labelCardinalitySource,
) (nodeVar string, ordered []string, ok bool) {
	// Reuse the min-label recogniser so the two peepholes can never disagree
	// about what shape they are looking at.
	nodeVar, scanLabel, extra, shapeOK := pickMinLabelShape(sel)
	if !shapeOK {
		return "", nil, false
	}
	// Stack-resident working set. Sized generously for real patterns and treated as a
	// LIMIT, not an assumption: a pattern with more labels than this simply keeps
	// today's plan, which is always sound.
	//
	// The arrays matter. The first cut allocated three slices — names, estimates and
	// candidates — before any veto ran, and since this probe is invoked on every
	// Selection (twice, counting the columnar guard) that showed up on the curated
	// suite as IC4/IC9 at 314 allocs/op against a 311 baseline, on queries that never
	// compose anything. pickMinLabel already pays for its own copies; duplicating
	// them for a probe that usually declines is not a cost the rest of the engine
	// should carry.
	const maxLabels = 8
	if len(extra)+1 > maxLabels {
		return "", nil, false
	}
	var nameBuf [maxLabels]string
	names := nameBuf[:0]
	names = append(names, scanLabel)
	names = append(names, extra...)
	if len(names) < 2 {
		// A single label is a plain scan; there is nothing to intersect.
		return "", nil, false
	}

	// Trustworthiness veto: every candidate's cardinality must be trustworthy
	// (#2076) — exact, or under MVCC churn the O(1) upper bound, which carries the
	// same churn term for every label and so preserves their order (rmp #3010).
	var estBuf [maxLabels]estimate
	ests := estBuf[:len(names)]
	for i, n := range names {
		ests[i] = labelCardinalityEstimate(labelSrc, n)
	}
	if planStaysDefault(ests...) {
		return "", nil, false
	}

	idSrc, _ := labelSrc.(labelIDResolver)
	var candBuf [maxLabels]labelCandidate
	cands := candBuf[:len(names)]
	for i, n := range names {
		c := labelCandidate{name: n, count: int64(ests[i].rows), synIdx: i}
		if idSrc != nil {
			if id, found := idSrc.ResolveLabelID(n); found {
				c.id, c.hasID = id, true
			}
		}
		cands[i] = c
	}

	// SMALLEST-FIRST, with a total order so plans are stable run to run: exact
	// count, then label id, then written position. The count ordering is what
	// makes Intersect clone the cheapest bitmap (§4).
	//
	// A stable INSERTION sort, not sort.SliceStable: the latter takes the slice as an
	// interface, which forces the backing array to the heap and costs an allocation
	// on every probe (escape analysis: "moved to heap: candBuf"). At n ≤ maxLabels an
	// insertion sort is also simply the faster algorithm, and it is stable, so the
	// tie-break order is preserved.
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && labelCandidateLess(cands[j], cands[j-1]); j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}

	// `ordered` is built only once the path is COMMITTED. Building it up front cost
	// an allocation on every probe that went on to decline, which is the majority of
	// them — the same lesson as the working arrays above.
	commit := func() []string {
		out := make([]string, len(cands))
		for i := range cands {
			cands[i].ordered = true
			out[i] = cands[i].name
		}
		return out
	}

	// An empty label makes the conjunction provably empty: fire immediately, so
	// the plan is an empty bitmap scan rather than a full scan of a populated
	// label followed by an all-dropping filter.
	if cands[0].count == 0 {
		return nodeVar, commit(), true
	}

	// THE GATE: a STRICT reduction in rows scanned.
	//
	// The intersection is worth taking exactly when it scans strictly fewer rows
	// than the best single-label scan available — that is, when
	// |L₁ ∩ … ∩ L_k| < min|Lᵢ|. The count is exact and free (AndCardinality
	// allocates nothing), so the condition is decidable without materialising.
	//
	// Why STRICT, and why this is the honest boundary rather than a tuned ratio:
	// when the intersection equals the smallest label the min-label scan already
	// scans exactly the rows the answer needs, so there are no rows left to remove.
	// All the intersection could still save is the per-row label re-check — and the
	// columnar filter chain removes that too, without giving up column-major
	// execution. Claiming the shape in that regime would take rows away from
	// nothing and cost the caller the unboxed path: measured, `MATCH (n:Nested:Big)`
	// with Nested ⊂ Big is served by ColumnarFilter over a 10-row scan, which the
	// intersection cannot improve on.
	//
	// So the rule is symmetric with the one the columnar recogniser already applies
	// to the min-label re-anchor (api.go: "columnar execution only removes a
	// constant factor from each scanned row, so it must never pre-empt the
	// re-anchor"): a rewrite may pre-empt another only when it removes ROWS, not
	// when it removes a constant factor. Here that cuts against the intersection,
	// and the gate says so.
	//
	// A resolver that cannot produce the per-label bitmaps declines: nothing about
	// the conjunction is then known, and the shipped plan is the honest answer.
	//
	// The paged engine (task 3531) answers from its token index: the population
	// of the AND of every label's candidate bitsets, an upper bound that never
	// under-counts (stale candidates await purge), at the cost of the labels'
	// token-index entries and no record read. Its gate is NOT strict: a
	// conjunction that removes no row still removes a record read per row. The
	// alternative plan scans the smallest label, reading each candidate's record
	// for the token recheck, and its residual label filter reads the record
	// again; the intersection rechecks each candidate once for every label. So
	// the paged gate admits whenever the bound does not exceed the smallest
	// label, and vetoes only when stale candidates push the bound above it.
	if ps := pagedOfLabelSrc(labelSrc); ps != nil {
		inter, gateOK := pagedLabelsCountBound(ps, names)
		if !gateOK || inter > uint64(cands[0].count) {
			return "", nil, false
		}
		return nodeVar, commit(), true
	}
	if bmSrc == nil {
		return "", nil, false
	}
	// Reuse the name buffer for the two smallest labels the gate asks about, so the
	// question itself allocates nothing.
	nameBuf[0], nameBuf[1] = cands[0].name, cands[1].name
	inter, gateOK := exactIntersectionCardinality(bmSrc, nameBuf[:2])
	if !gateOK {
		return "", nil, false
	}
	if inter >= uint64(cands[0].count) {
		return "", nil, false
	}
	return nodeVar, commit(), true
}

// labelCardinalitySource reports an intersection's exact size WITHOUT
// materialising it. Kept as its own narrow interface so the planner cannot
// accidentally reach for the bitmap-producing path when it only needs a count.
type labelCardinalitySource interface {
	ResolveLabelsCardinality(names []string) (uint64, bool)
}

// exactIntersectionCardinality returns the EXACT size of the labels' intersection,
// computed without materialising the result and without allocating.
//
// The first cut of this obtained the two per-label bitmaps and called
// AndCardinality on them. That was allocation-free only in the sense that
// AndCardinality itself allocates nothing — OBTAINING each bitmap clones the
// label's live set, and measurement caught it: +85.8% B/op on a break-even query
// the gate went on to DECLINE. A gate must cost less than the decision it informs,
// so the count now comes from label.Index.IntersectCardinality, which runs against
// the live bitmaps under one read-lock.
//
// Under MVCC churn the figure is an UPPER BOUND rather than the exact size (rmp
// #3010, [lpg.Graph.LabelsCountBound]); it carries the same churn term as the
// per-label bound it is compared with, so the gate compares raw counts.
//
// For three or more labels there is no k-way cardinality primitive, so the pairwise
// count over the two SMALLEST labels is used. That is sound because it is an UPPER
// bound — |L₁ ∩ … ∩ L_k| ≤ |L₁ ∩ L₂| — so a conjunction admitted on it can only
// shrink as the remaining labels are ANDed in (design §3.1).
//
// ok is false when the resolver cannot answer, in which case the caller keeps
// today's plan rather than guessing.
func exactIntersectionCardinality(bmSrc labelCardinalitySource, ordered []string) (uint64, bool) {
	if len(ordered) < 2 {
		return 0, false
	}
	return bmSrc.ResolveLabelsCardinality(ordered[:2])
}

// buildLabelIntersectionIfEnabled is the gated entry point, invoked from the
// Selection case of buildOperator AFTER the equality and key-set index seeks (so
// a more selective property seek always wins) and BEFORE
// buildMinLabelScanIfEnabled (which it strictly dominates when the gate admits,
// and which remains the fallback when it vetoes).
//
// It returns (op, true, nil) when the conjunction is served set-at-a-time — a
// NodeByLabelScan over the intersected bitmap, with NO residual Filter, because
// the bitmap subsumes it — and (nil, false, nil) when the optimisation is
// disabled or the pattern is not eligible.
func buildLabelIntersectionIfEnabled(
	sel *ir.Selection,
	labelSrc labelResolverIface,
	schema map[string]int,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || !bopts.bitmapIntersectEnabled {
		return nil, false, nil
	}
	// The gate needs only a cardinality source, and the live resolver already is
	// one; allocating an execLabelAdapter to reach it cost one allocation on every
	// probe, declined or not (escape analysis: "&execLabelAdapter{...} escapes to
	// heap"). The adapter is built only once the path is COMMITTED, where the
	// operator genuinely needs it.
	counter, canCount := labelSrc.(labelCardinalitySource)
	if !canCount {
		return nil, false, nil
	}
	nodeVar, ordered, ok := pickLabelIntersection(sel, labelSrc, counter)
	// USING SCAN v:L (rmp #2165) fixes the scanned label.
	if !ok || bopts.hints.forbidsIndex(nodeVar) {
		return nil, false, nil
	}
	// Bind the node at the next free schema slot — identical to what the default
	// NodeByLabelScan build leaves, so anything above reads the same column.
	schema[nodeVar] = schemaWidth(schema)
	// The paged engine (tasks 3451, 3531): a token-index scan over the AND of
	// the labels' candidate bitsets, each survivor rechecked once at the
	// snapshot.
	if ps := pagedOfLabelSrc(labelSrc); ps != nil {
		labelIntersectBuildCount.Add(1)
		return exec.NewPagedLabelScan(ps, ordered), true, nil
	}
	adapter := &execLabelAdapter{labelSrc: labelSrc}
	op := exec.NewNodeByLabelIntersectionScan(ordered, adapter)
	labelIntersectBuildCount.Add(1)
	return op, true, nil
}

// parallelIntersectionSource extends the intersection to the MORSEL-PARALLEL
// fused scan (#2133).
//
// Without it the headline query shape would not benefit at all. A bare
// `MATCH (n:A:B) RETURN n` is intercepted by [tryBuildParallelScanProject] before
// the Selection build this file's peephole hooks into, and that path anchors on
// the leaf's SINGLE label — walking all 100 000 members of one label in parallel
// and re-checking the rest per row in each worker. Parallelising the waste is
// still the waste: measured, the plain projection form stayed on
// ParallelScanProject while only the aggregate form picked up the intersection.
//
// So when the parallel leaf's optional Selection is exactly the bare multi-label
// LabelPredicate this file recognises, and the same exact gate admits, the row
// SOURCE becomes the intersected bitmap and the caller DROPS the Selection —
// because the bitmap subsumes it (§5). Workers then divide ~100 rows between them
// instead of ~100 000.
//
// It deliberately calls [pickLabelIntersection] rather than re-deriving the
// shape: in the parallel path sel.Child IS the NodeByLabelScan leaf, so the same
// recogniser and the same gate apply verbatim and the two entry points cannot
// diverge.
//
// ok is false when the optimisation is disabled, the shape does not match, the
// Selection belongs to a different variable, or the gate vetoes — in every case
// the caller keeps its existing single-label source and its Selection.
func parallelIntersectionSource(
	sel *ir.Selection,
	leafVar string,
	labelSrc labelResolverIface,
	bopts *buildOpts,
) (walker *lpgLabelWalker, card uint64, ok bool) {
	if bopts == nil || !bopts.bitmapIntersectEnabled || sel == nil {
		return nil, 0, false
	}
	// The paged engine (task 3531): the same gate, then the conjunction is
	// materialised through the AND of the labels' token-index bitsets, each
	// survivor rechecked at the statement's snapshot, so the caller's parallel
	// threshold judges the EXACT conjunction. Below it the statement stays
	// serial and its Selection build takes the PagedNodeScan conjunction; above
	// it the workers divide the conjunction's ids, never one label's.
	if ps := pagedOfLabelSrc(labelSrc); ps != nil {
		nodeVar, ordered, picked := pickLabelIntersection(sel, labelSrc, nil)
		if !picked || nodeVar != leafVar {
			return nil, 0, false
		}
		bm, err := pagedLabelBitmap(context.Background(), ps, ordered)
		if err != nil {
			return nil, 0, false
		}
		card := bm.GetCardinality()
		return &lpgLabelWalker{bm: bm, card: int(card)}, card, true
	}
	counter, canCount := labelSrc.(labelCardinalitySource)
	if !canCount {
		return nil, 0, false
	}
	nodeVar, ordered, picked := pickLabelIntersection(sel, labelSrc, counter)
	if !picked || nodeVar != leafVar {
		return nil, 0, false
	}
	return newLabelIntersectionWalker(ordered, labelSrc)
}

// newLabelIntersectionWalker builds a morsel source over the INTERSECTION of
// names, the k-way counterpart of [newLabelWalker]. names must already be ordered
// smallest-first by the planner (see [LabelIntersectResolver]).
func newLabelIntersectionWalker(names []string, labelSrc labelResolverIface) (*lpgLabelWalker, uint64, bool) {
	if labelSrc == nil || len(names) < 2 {
		return nil, 0, false
	}
	isect, isIntersect := labelSrc.(exec.LabelIntersectResolver)
	if !isIntersect {
		return nil, 0, false
	}
	bm := isect.ResolveLabelsBitmap(names)
	if bm == nil {
		return nil, 0, false
	}
	card := bm.GetCardinality()
	return &lpgLabelWalker{bm: bm, card: int(card)}, card, true
}

// compile-time assertions that the production resolvers satisfy the intersection
// contract, so a signature drift is a build error rather than a silent fallback
// to the scan-and-filter plan.
var (
	_ exec.LabelIntersectResolver = (*lpgLabelResolver)(nil)
	_ exec.LabelIntersectResolver = (*execLabelAdapter)(nil)
	_                             = roaring64.New
)
