package cypher

// rel_index_plan.go — the planner's relationship index access paths (rmp
// #2166, docs/design-schema-indexes-376.md §6.4).
//
// The shape served is one directed hop whose start node is the plan's first
// leaf:
//
//	Selection(pred)
//	└─ Expand (a)-[r:T]->(b) | (a)<-[r:T]-(b)
//	   └─ AllNodesScan(a) | NodeByLabelScan(a:L)
//
// When a relationship-property index on (T, p) covers a comparison of r.p in
// pred, the leaf-plus-Expand is replaced by an index seek; when no property
// index applies, a relationship LOOKUP index serves the unlabelled leaf with a
// type scan. The Selection always stays on top as the residual, so the seek
// only narrows the candidates and the rows are those of the scan it replaces.
//
// Declined (the plan is built exactly as before): an undirected hop, a
// variable-length or Expand(Into) hop, a named path, sibling relationship
// variables, more than one type, a leaf that is not the plan's first, a range
// wider than [rangeSeekMaxSelectivity] of the relationships of the type, and
// every write-path build (only the read path sets buildOpts.relIndexSeekEnabled, so no pending
// delta of an open transaction can make the index stale under a seek).

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
)

// relSeekPlan is the access path chosen for one hop.
type relSeekPlan struct {
	// fetch returns the instances the store's relationship indexes name at the
	// reader's snapshot, every candidate rechecked (D9a), or the read failure.
	fetch  func(context.Context) ([]exec.RelIndexHit, error)
	detail string
	shape  int // relSeekEq, relSeekRange or relScanType
}

// relIndexSeekBuildCount counts the relationship index access paths built; a
// process-global, monotonic diagnostic seam read by in-package tests.
var relIndexSeekBuildCount atomic.Uint64

const (
	relSeekEq = iota + 1
	relSeekRange
	relScanType
)

// relIndexSite is the shape a relationship index access path replaces: sel
// over zero or more stacked Selections over one Expand over the plan's first
// leaf. pred is the conjunction of every stacked predicate, sel's included,
// which is what the index may serve; inner are the stacked Selections below
// sel, top first, whose filters the seek must re-apply (rmp #3227: a label or
// property Selection of the far endpoint sits between a WHERE and its Expand,
// and hid the relationship predicate from the index).
type relIndexSite struct {
	ex        *ir.Expand
	pred      *ir.Selection
	inner     []*ir.Selection
	leafLabel string
}

// matchRelIndexSite recognises a [relIndexSite] under sel, or reports false.
func matchRelIndexSite(sel *ir.Selection, bopts *buildOpts) (relIndexSite, bool) {
	if sel.PredicateExpr == nil {
		return relIndexSite{}, false
	}
	n := 0
	cur := sel.Child
	for {
		s, ok := cur.(*ir.Selection)
		if !ok {
			break
		}
		if s.PredicateExpr == nil || (bopts != nil && bopts.seekHint[s]) {
			return relIndexSite{}, false
		}
		n++
		cur = s.Child
	}
	ex, ok := cur.(*ir.Expand)
	if !ok || ex.IntoVar != "" || ex.RelVar == "" || ex.PathVar != "" || len(ex.RelTypes) != 1 ||
		len(ex.SiblingRelVars) != 0 || ex.Direction == ir.DirectionBoth {
		return relIndexSite{}, false
	}
	leafLabel := ""
	switch l := ex.Child.(type) {
	case *ir.AllNodesScan:
		if l.NodeVar != ex.FromVar {
			return relIndexSite{}, false
		}
	case *ir.NodeByLabelScan:
		if l.NodeVar != ex.FromVar {
			return relIndexSite{}, false
		}
		leafLabel = l.Label
	default:
		return relIndexSite{}, false
	}
	// The lists are built only here: most chains of Selections end elsewhere, and every
	// Selection of a chain asks for its site.
	pred := sel
	var inner []*ir.Selection
	if n > 0 {
		inner = make([]*ir.Selection, 0, n)
		preds := append(make([]ast.Expression, 0, n+1), sel.PredicateExpr)
		for s, ok := sel.Child.(*ir.Selection); ok; s, ok = s.Child.(*ir.Selection) {
			inner = append(inner, s)
			preds = append(preds, s.PredicateExpr)
		}
		pred = newSel(preds, ex)
	}
	return relIndexSite{ex: ex, pred: pred, inner: inner, leafLabel: leafLabel}, true
}

// planRelIndexSite chooses the access path for site under the #2166 guards (the
// read-path switch, the planner hints, the selectivity gate), or reports false.
func planRelIndexSite(site relIndexSite, idxMgr *index.Manager, params map[string]expr.Value, bopts *buildOpts) (relSeekPlan, int, bool) {
	if bopts == nil || !bopts.relIndexSeekEnabled || idxMgr == nil || bopts.idxSnap.paged == nil {
		return relSeekPlan{}, -1, false
	}
	ex := site.ex
	// Planner hints (rmp #2165): a hint on the leaf node keeps the leaf; a hint
	// on the relationship chooses its path (USING INDEX r:T(p) a property seek on
	// p without the selectivity gate, USING SCAN r:T the LOOKUP type scan, even
	// under a labelled leaf).
	if h, _ := bopts.hints.leafHint(ex.FromVar); h != nil {
		return relSeekPlan{}, -1, false
	}
	relHint, relHintIdx := bopts.hints.leafHint(ex.RelVar)
	if relHint != nil && relHint.label != ex.RelTypes[0] {
		return relSeekPlan{}, -1, false
	}
	plan, ok := chooseRelSeek(bopts.context(), bopts.idxSnap.paged, idxMgr, ex.RelVar, ex.RelTypes[0], site.leafLabel, site.pred, params, relHint)
	return plan, relHintIdx, ok
}

// relIndexPathApplies reports whether a relationship index access path would
// replace the Expand under sel. The columnar expand chain asks it first and
// leaves the shape to the Selection build when it does (rmp #3227): the chain
// is a constant-factor win, the index a cardinality one.
func relIndexPathApplies(sel *ir.Selection, idxMgr *index.Manager, params map[string]expr.Value, bopts *buildOpts) bool {
	site, ok := matchRelIndexSite(sel, bopts)
	if !ok {
		return false
	}
	_, _, ok = planRelIndexSite(site, idxMgr, params, bopts)
	return ok
}

// tryBuildRelIndexChild builds the relationship index access path for sel's
// child, or reports ok=false and builds nothing. The stacked Selections between
// sel and the Expand are re-applied above the access path; sel's own filter is
// the caller's.
func tryBuildRelIndexChild(
	sel *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	site, ok := matchRelIndexSite(sel, bopts)
	if !ok || schemaWidth(schema) != 0 {
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil {
		return nil, false, nil
	}
	plan, relHintIdx, ok := planRelIndexSite(site, idxMgr, params, bopts)
	if !ok {
		return nil, false, nil
	}
	ex := site.ex
	fallback, err := buildOperator(ex, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	if schemaWidth(schema) != 4 {
		// Not the [a, a, r, b] row the seek emits (an Expand that grew a
		// stored-direction column): the fallback IS the plain plan.
		return withInnerFilters(fallback, site.inner, schema, lw, params, reg, bopts), true, nil
	}
	// The leaf label is checked per instance at the reader's snapshot (task 3455).
	cfg := exec.RelIndexScanConfig{
		Fallback:     fallback,
		FetchContext: plan.fetch,
		Detail:       plan.detail,
		Incoming:     ex.Direction == ir.DirectionIncoming,
	}
	if site.leafLabel != "" {
		cfg.Admit = pagedRelAdmit(bopts.idxSnap.paged, site.leafLabel)
	}
	relIndexSeekBuildCount.Add(1)
	bopts.hints.claim(relHintIdx)
	var op exec.Operator
	switch plan.shape {
	case relSeekEq:
		op = exec.NewDirectedRelationshipIndexSeek(&cfg)
	case relSeekRange:
		op = exec.NewDirectedRelationshipIndexSeekByRange(&cfg)
	default:
		op = exec.NewDirectedRelationshipTypeScan(&cfg)
	}
	return withInnerFilters(op, site.inner, schema, lw, params, reg, bopts), true, nil
}

// withInnerFilters re-applies the stacked Selections of a relationship index
// site above op, innermost first, as the plain build would have; each operator
// built here is profiled, since buildOperator's wrap point sees only the result.
func withInnerFilters(op exec.Operator, inner []*ir.Selection, schema map[string]int, lw *lpgNodeWalker,
	params map[string]expr.Value, reg expr.FunctionRegistry, bopts *buildOpts,
) exec.Operator {
	for i := len(inner) - 1; i >= 0; i-- {
		op = exec.NewFilter(profileIntermediate(bopts, op), newRowPredicate(inner[i].PredicateExpr, schema, lw.g, params, reg, bopts))
	}
	return op
}

// chooseRelSeek picks the access path for a hop of type relType bound to
// relVar: a property index covering a comparison of relVar in sel, else a
// LOOKUP index for an unlabelled leaf.
//
// The catalogue (idxMgr) decides which index exists; the chosen plan fetches from
// the store through ps.
func chooseRelSeek(ctx context.Context, ps exec.PagedSource, idxMgr *index.Manager, relVar, relType, leafLabel string, sel *ir.Selection, params map[string]expr.Value, hint *planHint) (relSeekPlan, bool) {
	lookup := false
	scanHint := hint != nil && hint.kind == hintScan
	indexHint := hint != nil && hint.kind == hintIndex
	for _, name := range idxMgr.ListIndexes() {
		sub, err := idxMgr.GetIndex(name)
		if err != nil {
			continue
		}
		idx, ok := sub.(*relprop.Index)
		if !ok {
			continue
		}
		if idx.IndexKind() == relprop.KindLookup {
			lookup = true
			continue
		}
		t, prop := idx.BoundRelationship()
		if t != relType || scanHint || (indexHint && prop != hint.prop) {
			continue
		}
		if p, ok := pagedRelPropertySeek(ctx, ps, idx, name, relVar, relType, prop, sel, params, indexHint); ok {
			return p, true
		}
	}
	if indexHint {
		return relSeekPlan{}, false
	}
	if lookup && (leafLabel == "" || scanHint) {
		return relSeekPlan{
			shape:  relScanType,
			detail: fmt.Sprintf("%s:%s", relVar, relType),
			fetch:  pagedRelTypeFetch(ps, relType),
		}, true
	}
	return relSeekPlan{}, false
}

// pagedRelPropertySeek builds the seek of idx (named name) for the comparisons of
// relVar.prop in sel, if any, served by the store's relationship property index on
// (relType, prop) with exact openCypher equality and exact open or closed
// range ends (NOTE 4706); the range selectivity gate reads the durable E(type)
// counter and the index's budgeted CountRange ([pagedRelRangeSelective]).
func pagedRelPropertySeek(ctx context.Context, ps exec.PagedSource, idx *relprop.Index, name, relVar, relType, prop string, sel *ir.Selection, params map[string]expr.Value, hinted bool) (relSeekPlan, bool) {
	detail := fmt.Sprintf("%s(%s) %s", name, prop, relVar)
	if np, ok := extractNumericRangePred(sel.PredicateExpr, relVar, params); ok && np.propKey == prop {
		if np.lo != nil && np.hi != nil && np.lo.sameExact(np.hi) {
			return relSeekPlan{shape: relSeekEq, detail: detail,
				fetch: pagedRelEqFetch(ps, relType, prop, np.lo.prop())}, true
		}
		lo, hi := pagedNumericBound(np.lo), pagedNumericBound(np.hi)
		if idx.IndexKind() != relprop.KindBTree || (!hinted && !pagedRelRangeSelective(ctx, ps, relType, prop, lo, hi)) {
			return relSeekPlan{}, false
		}
		return relSeekPlan{shape: relSeekRange, detail: detail,
			fetch: pagedRelRangeFetch(ps, relType, prop, lo, hi)}, true
	}
	sp, ok := extractStringRangePred(sel.PredicateExpr, relVar, params, false)
	if !ok || sp.propKey != prop {
		return relSeekPlan{}, false
	}
	lo, okLo := pagedStringRangeBound(sp.lo)
	hi, okHi := pagedStringRangeBound(sp.hi)
	if !okLo || !okHi {
		return relSeekPlan{}, false
	}
	if lo != nil && hi != nil && !lo.Exclusive && !hi.Exclusive {
		los, _ := lo.Value.String()
		his, _ := hi.Value.String()
		if los == his {
			return relSeekPlan{shape: relSeekEq, detail: detail,
				fetch: pagedRelEqFetch(ps, relType, prop, lo.Value)}, true
		}
	}
	if idx.IndexKind() != relprop.KindBTree || (!hinted && !pagedRelRangeSelective(ctx, ps, relType, prop, lo, hi)) {
		return relSeekPlan{}, false
	}
	return relSeekPlan{shape: relSeekRange, detail: detail,
		fetch: pagedRelRangeFetch(ps, relType, prop, lo, hi)}, true
}
