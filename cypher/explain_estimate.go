package cypher

// explain_estimate.go — cardinality-estimate annotations for the physical EXPLAIN
// rendering (task #2099, design docs/optimizer-activation-design.md §2.1 and
// docs/statistics-design.md). It turns the estimate-provenance providers that
// shipped INERT in #2076 / #2083 / #2097 / #2098 (labelCardinalityEstimate,
// relTypeCount, statsEqualityEstimate, statsRangeEstimate) into a
// USEFUL, OBSERVABLE planner signal by annotating each operator line of
// [Engine.Explain]'s rendered plan with an estimated row count and its
// provenance tag (exact / stats / heuristic).
//
// # Display-only
//
// Nothing here touches execution, results, or plan choice: it is consulted only
// by the EXPLAIN renderer ([explainWithIndexesNode]) to append a suffix to a
// line that would be printed anyway. The estimate providers remain the sole
// authority on the numbers, and the trustworthiness classification
// ([estimate.trustworthy]) still governs which plan the READ path builds — that
// path is unchanged. An absent, dirty, or stale statistic yields an estFallback
// estimate, which this module renders as NO annotation (never a fabricated
// exact), so a reader can always trust-rank what they see.
//
// # Snapshot consistency
//
// The estimate reads follow the established EXPLAIN precedent (the reorder /
// anchor-swap / min-label peepholes in [Engine.Explain]): they read through
// [Engine.liveEstimateView], a fresh read snapshot, because EXPLAIN is a
// diagnostic that executes nothing — there is no query the numbers must be
// consistent WITH (see the comment in [Engine.Explain]).
// Each provider read is individually lock-free and tear-free (the relationship
// statistics' atomic pointer, the statistics Collector's atomic-pointer snapshot, the label index
// cardinality, and the count store's node counter). The Run path consults the same
// providers through its statement's read view ([Engine.buildReadPhysicalNotes]).

import (
	"context"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// estimateAnnotation renders a trustworthy estimate as a plan-line suffix, or the
// empty string when the estimate is not trustworthy (estFallback / an unvalidated
// estHeuristic still carries a number, but only estExact/estStats/estHeuristic
// are shown — estFallback is omitted so no fabricated exact is ever printed).
//
// The forms are:
//
//	(est. rows=42, exact)       an exact, maintained count
//	(est. rows~17, heuristic)   a principled formula (1/NDV * N) — approximate
//
// A leading space is included so the caller appends it directly. estStats is
// rendered by [estimateAnnotationWithError], which also prints the certified
// error term.
func estimateAnnotation(e estimate) string {
	switch e.source {
	case estExact:
		return fmt.Sprintf(" (est. rows=%d, exact)", estRows(e.rows))
	case estBound:
		// An upper bound read in O(1) under MVCC churn (rmp #3010): rendered with
		// the approximation marker, never as exact.
		return fmt.Sprintf(" (est. rows~%d, bound)", estRows(e.rows))
	case estStats:
		// A stats estimate without an explicit error term still prints its tag;
		// callers with the certified error use estimateAnnotationWithError.
		return fmt.Sprintf(" (est. rows~%d, stats)", estRows(e.rows))
	case estSample:
		return fmt.Sprintf(" (est. rows~%d, sample)", estRows(e.rows))
	case estHeuristic:
		return fmt.Sprintf(" (est. rows~%d, heuristic)", estRows(e.rows))
	default: // estFallback — absent or stale statistic; omit rather than fabricate.
		return ""
	}
}

// estimateAnnotationWithError renders a range estimate, appending the certified
// absolute selectivity error term (delta = 1/B + Delta/N, design
// docs/statistics-design.md §3) for an estStats verdict. A demoted (estFallback)
// range estimate is omitted, exactly like [estimateAnnotation].
func estimateAnnotationWithError(e estimate, absErr float64) string {
	if e.source == estStats {
		return fmt.Sprintf(" (est. rows~%d, stats, err=%.4f)", estRows(e.rows), absErr)
	}
	return estimateAnnotation(e)
}

// estRows rounds a float estimate to the nearest non-negative integer for
// display. Row counts are conceptually whole; the providers already clamp to
// [0, N], so a negative value cannot arise, but the guard keeps the render total.
func estRows(rows float64) int64 {
	if rows < 0 || math.IsNaN(rows) {
		return 0
	}
	return int64(math.Round(rows))
}

// scanEstimate returns the estimate for a leaf scan operator, together with the
// suffix the tree renderer appends for it:
// AllNodesScan renders the exact total live-node count ([liveNodeTotal]),
// and NodeByLabelScan the exact live count for its label (labelCardinalityEstimate).
// Both are estExact. A nil resolver or graph yields no annotation.
func scanEstimate(plan ir.LogicalPlan, labelSrc *lpgLabelResolver, g *lpg.ReadView[string, float64]) (est estimate, annot string, ok bool) {
	switch p := plan.(type) {
	case *ir.AllNodesScan:
		if g == nil {
			return estimate{}, "", false
		}
		ps := pagedOf(g)
		// Paged engine (D575): the durable node counter at the view's
		// snapshot; a declined counter (D24) renders no annotation.
		n, ok := pagedNodeCount(resolverContext(labelSrc), ps, "")
		if !ok {
			return estimate{}, "", false
		}
		e := estimate{rows: float64(n), source: estExact}
		return e, estimateAnnotation(e), true
	case *ir.NodeByLabelScan:
		if labelSrc == nil {
			return estimate{}, "", false
		}
		e := labelCardinalityEstimate(labelSrc, p.Label)
		return e, estimateAnnotation(e), true
	default:
		return estimate{}, "", false
	}
}

// labelScanEstimate returns the exact live count for a NodeByLabelScan
// on a specific label. It is used both for the general scan leaf and for the
// min-label-rewritten leaf (which scans the chosen smaller label).
func labelScanEstimate(labelSrc *lpgLabelResolver, label string) (est estimate, annot string, ok bool) {
	if labelSrc == nil {
		return estimate{}, "", false
	}
	e := labelCardinalityEstimate(labelSrc, label)
	return e, estimateAnnotation(e), true
}

// selectionEstimate returns the estimate for a Selection whose
// child is a scan leaf, derived from the predicate shape:
//
//   - An equality n.prop = literal → the exact per-value MCV count when the
//     literal is a tracked heavy hitter AND the statistic behind it is still fresh
//     (estExact), a demotion to estFallback (omitted) when it is not (rmp #2772),
//     else the 1/NDV * N average (estHeuristic).
//   - A single range comparison n.prop <op> x → the equi-depth histogram estimate
//     (estStats) with its certified error, or estFallback (omitted) when the
//     statistic is absent or stale.
//
// It returns the empty string for any other predicate shape (a bare label
// predicate, a compound AND/OR, an IS NULL, …) or a child that is not a scan
// leaf — the honest "no derivable estimate" case.
func selectionEstimate(sel *ir.Selection, labelSrc *lpgLabelResolver, params map[string]expr.Value) (est estimate, annot string, ok bool) {
	if labelSrc == nil {
		return estimate{}, "", false
	}
	sh, okShape := selectionEstimateShape(sel, params)
	if !okShape {
		return estimate{}, "", false
	}
	// Equality predicate: MCV-exact or 1/NDV heuristic.
	if sh.eqLiteral != nil {
		e := statsEqualityEstimate(labelSrc, sh.label, sh.prop, sh.eqLiteral)
		return e, estimateAnnotation(e), true
	}
	// Single range comparison: equi-depth histogram estimate + certified error.
	e, absErr := statsRangeEstimate(labelSrc, sh.label, sh.prop, sh.rangeOp, sh.rangeBound)
	return e, estimateAnnotationWithError(e, absErr), true
}

// selectionEstimateShape is the (label, property, predicate) decomposition
// [selectionEstimate] acts on: which statistic answers the Selection, and with
// which argument.
//
// It is factored out of [selectionEstimate] rather than duplicated beside it so
// that the (label, property) a q-error is attributed to (rmp #2767,
// [statsPairForSelection]) is by construction the pair the estimate was actually
// derived from. A second, parallel extraction would be free to drift, and the
// attribution would then blame the wrong statistic — which is worse than not
// attributing at all, since the whole point of the accessor is to tell a caller
// what to refresh.
//
// ok is false for a Selection whose child is not a scan leaf, or whose predicate is
// neither a single equality against a literal nor a single range comparison — the
// honest "no derivable estimate" case.
type selectionEstShape struct {
	// label is the scan leaf's label, "" for an AllNodesScan (which has no
	// (label, property) statistic and always resolves to estFallback).
	label string
	// prop is the property key the predicate reads.
	prop string
	// eqLiteral is the right-hand literal of an equality predicate, and nil when
	// the shape is a range comparison instead. Exactly one of eqLiteral and
	// rangeBound is non-nil.
	eqLiteral expr.Value
	// rangeOp and rangeBound are the comparison, oriented as "prop <op> bound".
	rangeOp    stats.Op
	rangeBound expr.Value
}

func selectionEstimateShape(sel *ir.Selection, params map[string]expr.Value) (selectionEstShape, bool) {
	if sel == nil || sel.PredicateExpr == nil {
		return selectionEstShape{}, false
	}
	nodeVar, label, isScan := scanLeafNodeVar(sel.Child)
	if !isScan {
		return selectionEstShape{}, false
	}
	if prop, lit, okEq := extractEqFromAST(sel.PredicateExpr, nodeVar, params); okEq && lit != nil {
		return selectionEstShape{label: label, prop: prop, eqLiteral: lit}, true
	}
	if prop, op, bound, okRange := extractRangeComparison(sel.PredicateExpr, nodeVar, params); okRange {
		return selectionEstShape{label: label, prop: prop, rangeOp: op, rangeBound: bound}, true
	}
	return selectionEstShape{}, false
}

// extractRangeComparison decomposes a single comparison predicate
// (nodeVar.prop <op> x, or its mirror x <op> nodeVar.prop) into the property key,
// the equivalent [stats.Op], and the bound value, for op ∈ {<, <=, >, >=}. It
// mirrors the operator when the property is on the right so the returned op is
// always oriented as "prop <op> bound". ok is false for any other shape,
// including a two-sided AND range (a single-op histogram estimate is not defined
// for it here) — that case falls through to no annotation.
func extractRangeComparison(e ast.Expression, nodeVar string, params map[string]expr.Value) (prop string, op stats.Op, bound expr.Value, ok bool) {
	bo, isBO := e.(*ast.BinaryOp)
	if !isBO {
		return "", 0, nil, false
	}
	var sop stats.Op
	switch bo.Operator {
	case "<":
		sop = stats.OpLt
	case "<=":
		sop = stats.OpLe
	case ">":
		sop = stats.OpGt
	case ">=":
		sop = stats.OpGe
	default:
		return "", 0, nil, false
	}
	// Property on the left: prop <op> bound.
	if pk, isProp := nodePropKey(bo.Left, nodeVar); isProp {
		if v, err := astLiteralToValue(bo.Right, params); err == nil && v != nil {
			return pk, sop, v, true
		}
		return "", 0, nil, false
	}
	// Property on the right: bound <op> prop ≡ prop <op'> bound.
	if pk, isProp := nodePropKey(bo.Right, nodeVar); isProp {
		if v, err := astLiteralToValue(bo.Left, params); err == nil && v != nil {
			return pk, mirrorStatsOp(sop), v, true
		}
	}
	return "", 0, nil, false
}

// mirrorStatsOp reverses a comparison operator's sense, used when the property
// operand sits on the right of the comparison (x < n.p ≡ n.p > x).
func mirrorStatsOp(op stats.Op) stats.Op {
	switch op {
	case stats.OpLt:
		return stats.OpGt
	case stats.OpLe:
		return stats.OpGe
	case stats.OpGt:
		return stats.OpLt
	case stats.OpGe:
		return stats.OpLe
	default:
		return op
	}
}

// expandEstimate returns the estimate for an Expand: the
// degree D(label, relType, dir) — the expected total number of rows
// the expansion emits when driven by every node of the source label — when the
// expand has exactly one relationship type, a directed traversal (outgoing or
// incoming), and a resolvable source label. It comes from the statistics of the last
// refresh (estStats) or from a sample (estSample), or is an exact zero; without any it is
// estFallback (omitted). Any unresolvable shape (multi-type, undirected, unknown source
// label) yields no annotation.
func expandEstimate(exp *ir.Expand, labelSrc *lpgLabelResolver) (est estimate, annot string, ok bool) {
	if labelSrc == nil || len(exp.RelTypes) != 1 {
		return estimate{}, "", false
	}
	var dir count.Direction
	switch exp.Direction {
	case ir.DirectionOutgoing:
		dir = count.Out
	case ir.DirectionIncoming:
		dir = count.In
	default:
		// Undirected (DirectionBoth) has no single D cell; omit.
		return estimate{}, "", false
	}
	label, okLabel := expandFromLabel(exp)
	if !okLabel {
		return estimate{}, "", false
	}
	rels := countRelType(labelSrc, exp.RelTypes[0])
	e := rels.at(relEnd{label: label, dir: dir}, roughly).estimate
	return e, estimateAnnotation(e), true
}

// expandFromLabel finds the label of the Expand's source node by descending the
// child subplan (through any residual Selection wrappers) to the NodeByLabelScan
// that binds FromVar. ok is false when the source is not a single labelled scan
// (an unlabelled AllNodesScan, a chained expand, a join, …) — in which case no
// single-label degree estimate is defined.
func expandFromLabel(exp *ir.Expand) (string, bool) {
	child := exp.Child
	for {
		switch c := child.(type) {
		case *ir.NodeByLabelScan:
			if c.NodeVar == exp.FromVar {
				return c.Label, true
			}
			return "", false
		case *ir.Selection:
			child = c.Child
		default:
			return "", false
		}
	}
}

// withinSeekBudget reports whether the gate of the range seeks admits n entries for the label of sel.
func withinSeekBudget(sel *ir.Selection, g *lpg.ReadView[string, float64], n int64) bool {
	scan, ok := sel.Child.(*ir.NodeByLabelScan)
	if !ok {
		return false
	}
	budget, ok := rangeSeekBudget(context.Background(), g, scan.Label)
	return ok && n >= 0 && uint64(n) <= budget
}

// rangeSeekInRangeCount recomputes the EXACT in-range index count for a Selection
// that the range-seek peephole (#1505) chose to serve as a NodeByIndexRangeScan.
// It reuses the same predicate extraction and covering-btree lookup the seek
// builder uses, then re-runs the exact count with an unbounded budget so the
// returned value is the true in-range cardinality (not the early-exit gate count).
// It is called ONLY when the seek has already fired, so the range is provably
// selective (≤ rangeSeekMaxSelectivity of the label) and the count is cheap. ok
// is false only if the shape is not recoverable, in which case the leaf renders
// without an annotation.
// prefixSeek must carry the same STARTS WITH gate the build used, so the shape
// recovered here is the shape that actually fired (#2127).
func rangeSeekInRangeCount(sel *ir.Selection, idxMgr *index.Manager, g *lpg.ReadView[string, float64], params map[string]expr.Value, prefixSeek bool) (int64, bool) {
	if idxMgr == nil || g == nil || sel.PredicateExpr == nil {
		return 0, false
	}
	lblScan, ok := sel.Child.(*ir.NodeByLabelScan)
	if !ok || lblScan.Label == "" {
		return 0, false
	}
	const fullBudget = ^uint64(0) // never early-exit: count the whole (selective) range.

	// String range over a bound string btree.
	ps := pagedOf(g)
	if pred, okPred := extractStringRangePred(sel.PredicateExpr, lblScan.NodeVar, params, prefixSeek); okPred {
		if sub, okSub := findBoundStringBTree(idxMgr, lblScan.Label, pred.propKey); okSub {
			if ps != nil {
				// Paged engine (D575): the catalogued index has no in-memory
				// content; count the paged index at the view's snapshot, as the
				// seek's own selectivity gate does ([tryStringRangeSeek]).
				lo, okLo := pagedStringRangeBound(pred.lo)
				hi, okHi := pagedStringRangeBound(pred.hi)
				if !okLo || !okHi {
					return 0, false
				}
				cnt, exact := pagedRangeCountFn(context.Background(), ps, lblScan.Label, pred.propKey, lo, hi)(fullBudget)
				return int64(cnt), exact
			}
			lo := ""
			if pred.lo != nil {
				if sv, okSv := pred.lo.Value.(expr.StringValue); okSv {
					lo = string(sv)
				}
			}
			if pred.hi != nil {
				hi := ""
				if sv, okSv := pred.hi.Value.(expr.StringValue); okSv {
					hi = string(sv)
				}
				if cnt, exact := sub.RangeCount(lo, hi, fullBudget); exact {
					return int64(cnt), true
				}
			} else if cnt, exact := sub.RangeCountFrom(lo, fullBudget); exact {
				return int64(cnt), true
			}
		}
	}

	// Numeric range over the unified float64 btree companion.
	if pred, okPred := extractNumericRangePred(sel.PredicateExpr, lblScan.NodeVar, params); okPred {
		if sub, okSub := findBoundNumericRange(idxMgr, lblScan.Label, pred.propKey); okSub {
			if ps != nil {
				cnt, exact := pagedRangeCountFn(context.Background(), ps, lblScan.Label, pred.propKey, pagedNumericBound(pred.lo), pagedNumericBound(pred.hi))(fullBudget)
				return int64(cnt), exact
			}
			lo, hi := rangeBoundFloats(pred)
			if cnt, exact := sub.RangeCount(lo, hi, fullBudget); exact {
				return int64(cnt), true
			}
		}
	}
	return 0, false
}

// rangeSeekLeafEstimate returns the exact in-range count for a rewritten
// NodeByIndexRangeScan leaf as an estExact estimate, or the empty string when the
// count cannot be recovered.
func rangeSeekLeafEstimate(sel *ir.Selection, idxMgr *index.Manager, g *lpg.ReadView[string, float64], params map[string]expr.Value, prefixSeek bool) (est estimate, annot string, ok bool) {
	// A range that the gate declines is not what the leaf reads: the seek is that of another
	// condition ([tryConjunctSeek]), or one that a hint asked for.
	if cnt, okCnt := rangeSeekInRangeCount(sel, idxMgr, g, params, prefixSeek); okCnt && withinSeekBudget(sel, g, cnt) {
		e := estimate{rows: float64(cnt), source: estExact}
		return e, estimateAnnotation(e), true
	}
	return estimate{}, "", false
}
