package cypher

// bsi_index.go — the engine side of the bit-sliced index (rmp #3200, design
// docs/design-schema-indexes-376.md §5): CREATE INDEX … OPTIONS {indexType:
// 'bsi'}, its rebuild on open, its use by the numeric range seek, and the
// NodeIndexAggregation pushdown.
//
// # Durability (design D7)
//
// Only the definition is durable: a CREATE INDEX record of kind
// txn.IndexKindBSI, gated behind txn.OpRecordV4 like every kind an older build
// would misread, and the same kind byte in indexdefs.bin. The structure has no
// serialised form (bsi.Index does not implement index.Serializer), so the
// checkpointer persists no payload for it and recovery rebuilds it from the
// graph.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	sindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// projectBSIPropValue classifies a property payload for the bit-sliced index:
// an INTEGER is sliced, any other present value is kept as "other", and an
// absent payload is no value.
func projectBSIPropValue(v any) bsi.State {
	pv, ok := propValueOf(v)
	if !ok {
		return bsi.State{}
	}
	if pv.Kind() == lpg.PropInt64 {
		if i, ok := pv.Int64(); ok {
			return bsi.State{Kind: bsi.Int, V: i}
		}
	}
	return bsi.State{Kind: bsi.Other}
}

// newBoundNodeBSIIndex builds a bsi.Index bound to (label, prop) on g, from
// the same reads the hash and btree bindings use.
func newBoundNodeBSIIndex(g *lpg.ReadView[string, float64], label, prop string) (*bsi.Index, error) {
	labelID, propID, err := indexTokenIDs(g, label, prop)
	if err != nil {
		return nil, err
	}
	rawValue := nodeIndexRawValue(g, prop)
	return bsi.New(bsi.Binding{
		PropertyID: propID,
		LabelID:    labelID,
		Label:      label,
		Property:   prop,
		Project:    projectBSIPropValue,
		Eligible:   nodeIndexEligible(g, labelID),
		Current: func(id graph.NodeID) bsi.State {
			pv, ok := rawValue(id)
			if !ok {
				return bsi.State{}
			}
			return projectBSIPropValue(pv)
		},
	})
}

// backfillNodeBSIIndex loads every node of label holding prop AS OF rv's
// instant into idx. It follows the two-phase scan and the cancellation-poll
// granularity of [Engine.backfillNodeBTreeIndexNumeric]; on cancellation it
// returns ctx.Err() and the index, never registered, is discarded.
func (e *Engine) backfillNodeBSIIndex(
	ctx context.Context, rv *lpg.ReadView[string, float64], idx *bsi.Index, label, prop string,
) error {
	mapper := rv.AdjList().Mapper()
	type nodeRef struct {
		key string
		id  graph.NodeID
	}
	refs := make([]nodeRef, 0, mapper.Len())
	mapper.Walk(func(id graph.NodeID, key string) bool {
		refs = append(refs, nodeRef{id: id, key: key})
		return true
	})
	ids := make([]graph.NodeID, 0, len(refs))
	states := make([]bsi.State, 0, len(refs))
	for i := range refs {
		if i&pollGranularityMask == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		r := refs[i]
		if rv.IsTombstoned(r.id) || !rv.HasNodeLabel(r.key, label) {
			continue
		}
		pv, ok := rv.GetNodeProperty(r.key, prop)
		if !ok {
			continue
		}
		ids = append(ids, r.id)
		states = append(states, projectBSIPropValue(pv))
	}
	idx.Load(ids, states)
	return nil
}

// runCreateBSIIndex executes CREATE INDEX … OPTIONS {indexType: 'bsi'} under
// the same serialisation as [Engine.runCreateHashIndex].
func (e *Engine) runCreateBSIIndex(ctx context.Context, p *ir.CreateIndex, idxMgr *index.Manager) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return nil, err
	}
	defer e.schemaGate.StrongUnlock()
	if e.store == nil {
		return e.createBSIIndexLocked(ctx, p, idxMgr, nil)
	}
	tx, err := e.store.BeginCtx(ctx)
	if err != nil {
		return nil, err
	}
	res, rerr := e.createBSIIndexLocked(ctx, p, idxMgr, tx)
	_ = tx.Rollback() // guarded no-op after CommitWALOnly
	return res, rerr
}

// createBSIIndexLocked is [Engine.createHashIndexLocked] for one bit-sliced
// index: the same build-log protocol (record, wait out deciding commits, scan a
// snapshot, replay and register under one exclusive hold), the same
// record-before-commit order of the definition (#F-STORE1), and the same
// unwind when the WAL commit fails (registered ⇔ durable). It builds no
// numeric companion.
func (e *Engine) createBSIIndexLocked(ctx context.Context, p *ir.CreateIndex, idxMgr *index.Manager, tx *txn.Tx[string, float64]) (*Result, error) {
	if _, gerr := idxMgr.GetIndex(p.Name); gerr == nil {
		if p.IfNotExists {
			return emptyDDLResult(), nil
		}
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name,
			fmt.Errorf("%w: %q", index.ErrIndexExists, p.Name))
	}
	buildLog, scanView, releaseScanView, err := e.beginIndexBuild(ctx, idxMgr, p.Label, p.Property)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	defer idxMgr.AbandonBuild(buildLog)
	defer releaseScanView()

	idx, err := newBoundNodeBSIIndex(e.g.ReadAt(nil), p.Label, p.Property)
	if err != nil {
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	if berr := e.backfillNodeBSIIndex(ctx, scanView, idx, p.Label, p.Property); berr != nil {
		return nil, berr
	}
	releaseScanView()

	if ferr := idxMgr.FinishBuild(buildLog, func(reg index.RegisterFunc) error {
		if cerr := reg(p.Name, idx); cerr != nil {
			return fmt.Errorf("exec: CreateIndex %q: %w", p.Name, cerr)
		}
		return nil
	}); ferr != nil {
		if p.IfNotExists && errors.Is(ferr, index.ErrIndexExists) {
			return emptyDDLResult(), nil
		}
		return nil, ferr
	}
	e.ClearPlanCache()
	e.recordBSIIndexDef(p.Name, p.Label, p.Property)
	if tx != nil {
		if err := commitIndexTx(tx, txn.OpCreateIndex, txn.IndexKindBSI, p.Label, p.Property, p.Name); err != nil {
			e.forgetIndexDef(p.Name)
			if derr := idxMgr.DropIndex(p.Name); derr != nil {
				return nil, errors.Join(err, fmt.Errorf("cypher: unwind CREATE INDEX registration: %w", derr))
			}
			e.ClearPlanCache()
			return nil, err
		}
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.IndexesAdded++ }), nil
}

// recordBSIIndexDef records a bit-sliced index definition; see
// [Engine.recordIndexDef].
func (e *Engine) recordBSIIndexDef(name, label, property string) {
	e.indexDefReg.record(name, indexDefEntry{bsi: true, label: label, property: property})
	e.syncIndexCount()
}

// registerRecoveredBSIIndex rebuilds a recovered bit-sliced index from the
// recovered graph and registers it (design D7). The live view is read for the
// reason [Engine.registerRecoveredIndexes] gives: recovery runs before the
// engine is published, so the live state is the committed state.
func (e *Engine) registerRecoveredBSIIndex(d IndexDef) {
	e.indexDefReg.record(d.Name, indexDefEntry{bsi: true, label: d.Label, property: d.Property})
	idxMgr := e.g.IndexManager()
	if _, gerr := idxMgr.GetIndex(d.Name); gerr == nil {
		return
	}
	idx, err := newBoundNodeBSIIndex(e.g.ReadAt(nil), d.Label, d.Property)
	if err != nil {
		return
	}
	e.populateRecoveredIndex(d.Name, d.Label, d.Property, idx, func() {
		// A background context never cancels, so the backfill cannot fail.
		_ = e.backfillNodeBSIIndex(context.Background(), e.g.ReadAt(nil), idx, d.Label, d.Property)
	})
	_ = idxMgr.CreateIndex(d.Name, idx) // absorb ErrIndexExists
}

// findBoundBSI returns the bit-sliced index covering (label, propKey) and its
// name. pending declines exactly as for [findBoundNumericBTree] (rmp #2814).
func findBoundBSI(idxMgr *index.Manager, label, propKey string, pending *pendingIndexDelta) (*bsi.Index, string, bool) {
	if idxMgr == nil || pending.blocksNodeIndex(label, propKey) {
		return nil, "", false
	}
	for _, name := range idxMgr.ListIndexes() {
		sub, err := idxMgr.GetIndex(name)
		if err != nil || sub.Kind() != "bsi" {
			continue
		}
		x, ok := sub.(*bsi.Index)
		if !ok {
			continue
		}
		if l, p, _ := x.BoundNode(); l == label && p == propKey {
			return x, name, true
		}
	}
	return nil, "", false
}

// findBoundNumericRange returns the index a numeric RANGE access over
// (label, propKey) reads: the numeric btree companion when one covers the pair,
// otherwise a bit-sliced index (design §5.3). The btree is preferred because it
// was measured faster for every range the seek gate admits: a btree range costs
// O(log n + k), a BSI range O(n · planes / 64) (rmp #3200, design §11). The BSI
// still serves aggregates through NodeIndexAggregation.
func findBoundNumericRange(idxMgr *index.Manager, label, propKey string, pending *pendingIndexDelta) (boundNumericRange, bool) {
	if bt, ok := findBoundNumericBTree(idxMgr, label, propKey, pending); ok {
		return bt, true
	}
	if x, _, ok := findBoundBSI(idxMgr, label, propKey, pending); ok {
		return x, true
	}
	return nil, false
}

// bsiRangeDetail returns the EXPLAIN detail of a range seek over sel that a
// bit-sliced index serves, or "" (design D8).
func bsiRangeDetail(sel *ir.Selection, idxMgr *index.Manager, params map[string]expr.Value) string {
	scan, ok := sel.Child.(*ir.NodeByLabelScan)
	if !ok || sel.PredicateExpr == nil {
		return ""
	}
	pred, ok := extractNumericRangePred(sel.PredicateExpr, scan.NodeVar, params)
	if !ok {
		return ""
	}
	if _, ok := findBoundNumericBTree(idxMgr, scan.Label, pred.propKey, nil); ok {
		return ""
	}
	if _, name, ok := findBoundBSI(idxMgr, scan.Label, pred.propKey, nil); ok {
		return " [index=" + name + " (bsi)]"
	}
	return ""
}

// ── NodeIndexAggregation ─────────────────────────────────────────────────────

// bsiAggKind is one aggregate the index can answer.
type bsiAggKind uint8

const (
	bsiAggCount bsiAggKind = iota
	bsiAggSum
	bsiAggAvg
	bsiAggMin
	bsiAggMax
)

// bsiAggShape is an aggregation the index can serve: every aggregate over
// nodeVar.prop of label, optionally restricted to the integer interval
// [lo, hi] (ranged).
type bsiAggShape struct {
	idx     *bsi.Index
	name    string
	label   string
	prop    string
	nodeVar string
	kinds   []bsiAggKind
	outs    []string
	lo, hi  int64
	ranged  bool
}

// matchBSIAggregation recognises the shape design §5.3 admits:
//
//   - no grouping key, and every aggregate a non-DISTINCT sum, avg, min, max or
//     count whose argument is nodeVar.prop for one property;
//   - the child is a bare NodeByLabelScan, or a Selection over one whose whole
//     predicate is a conjunction of comparisons of nodeVar.prop with INTEGER
//     literals or parameters ([extractExactIntRange]);
//   - a bit-sliced index covers (label, prop), with no pending delta on it.
//
// Every other shape is declined and costs nothing.
func matchBSIAggregation(p *ir.EagerAggregation, idxMgr *index.Manager, params map[string]expr.Value, pending *pendingIndexDelta) (bsiAggShape, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) == 0 || idxMgr == nil {
		return bsiAggShape{}, false
	}
	var scan *ir.NodeByLabelScan
	var pred ast.Expression
	switch c := p.Child.(type) {
	case *ir.NodeByLabelScan:
		scan = c
	case *ir.Selection:
		s, ok := c.Child.(*ir.NodeByLabelScan)
		if !ok || c.PredicateExpr == nil {
			return bsiAggShape{}, false
		}
		scan, pred = s, c.PredicateExpr
	default:
		return bsiAggShape{}, false
	}
	if scan.Label == "" {
		return bsiAggShape{}, false
	}
	shape := bsiAggShape{label: scan.Label, nodeVar: scan.NodeVar, lo: math.MinInt64, hi: math.MaxInt64}
	for _, a := range p.Aggregates {
		if a.Distinct || a.SecondArgExpr != nil || a.ArgumentExpr == nil {
			return bsiAggShape{}, false
		}
		key, ok := nodePropKey(a.ArgumentExpr, scan.NodeVar)
		if !ok || (shape.prop != "" && key != shape.prop) {
			return bsiAggShape{}, false
		}
		shape.prop = key
		var k bsiAggKind
		switch strings.ToLower(a.Function) {
		case "count":
			k = bsiAggCount
		case "sum":
			k = bsiAggSum
		case "avg":
			k = bsiAggAvg
		case "min":
			k = bsiAggMin
		case "max":
			k = bsiAggMax
		default:
			return bsiAggShape{}, false
		}
		shape.kinds = append(shape.kinds, k)
		shape.outs = append(shape.outs, a.OutputName)
	}
	if pred != nil {
		key, lo, hi, ok := extractExactIntRange(pred, scan.NodeVar, params)
		if !ok || key != shape.prop {
			return bsiAggShape{}, false
		}
		shape.lo, shape.hi, shape.ranged = lo, hi, true
	}
	x, name, ok := findBoundBSI(idxMgr, shape.label, shape.prop, pending)
	if !ok {
		return bsiAggShape{}, false
	}
	shape.idx, shape.name = x, name
	return shape, true
}

// extractExactIntRange returns the integer interval [lo, hi] that e, a
// conjunction of comparisons nodeVar.prop <op> INTEGER (op one of = < <= > >=,
// either side), admits for an INTEGER value of prop. ok is false for any other
// conjunct, a second property, a non-integer operand, or a missing parameter:
// the aggregate pushdown has no residual filter, so the predicate must be
// captured whole. An unsatisfiable conjunction yields lo > hi.
func extractExactIntRange(e ast.Expression, nodeVar string, params map[string]expr.Value) (prop string, lo, hi int64, ok bool) {
	lo, hi = math.MinInt64, math.MaxInt64
	var walk func(e ast.Expression) bool
	walk = func(e ast.Expression) bool {
		bo, isBin := e.(*ast.BinaryOp)
		if !isBin {
			return false
		}
		if strings.EqualFold(bo.Operator, "AND") {
			return walk(bo.Left) && walk(bo.Right)
		}
		op := bo.Operator
		key, isProp := nodePropKey(bo.Left, nodeVar)
		operand := bo.Right
		if !isProp {
			if key, isProp = nodePropKey(bo.Right, nodeVar); !isProp {
				return false
			}
			operand = bo.Left
			switch op {
			case "<":
				op = ">"
			case "<=":
				op = ">="
			case ">":
				op = "<"
			case ">=":
				op = "<="
			}
		}
		if prop != "" && key != prop {
			return false
		}
		prop = key
		v, isInt := intOperand(operand, params)
		if !isInt {
			return false
		}
		switch op {
		case "=":
			lo, hi = max(lo, v), min(hi, v)
		case ">=":
			lo = max(lo, v)
		case "<=":
			hi = min(hi, v)
		case ">":
			if v == math.MaxInt64 {
				lo, hi = 1, 0
			} else {
				lo = max(lo, v+1)
			}
		case "<":
			if v == math.MinInt64 {
				lo, hi = 1, 0
			} else {
				hi = min(hi, v-1)
			}
		default:
			return false
		}
		return true
	}
	if !walk(e) {
		return "", 0, 0, false
	}
	return prop, lo, hi, true
}

// intOperand returns the value of an INTEGER literal or of a parameter bound to
// an INTEGER.
func intOperand(e ast.Expression, params map[string]expr.Value) (int64, bool) {
	switch lit := e.(type) {
	case *ast.IntLiteral:
		return lit.Value, true
	case *ast.Parameter:
		if v, ok := params[lit.Name].(expr.IntegerValue); ok {
			return int64(v), true
		}
	}
	return 0, false
}

// bsiAggSource computes a [bsiAggShape] at execution: it implements
// exec.IndexAggregateSource.
type bsiAggSource struct {
	labelBM func() *roaring64.Bitmap
	shape   bsiAggShape
	cols    []int // output column of each aggregate
	width   int
}

// Aggregate reads one index version and the label bitmap of the reader's
// snapshot and computes every aggregate exactly, or declines (ok=false) when the
// result could differ from the row path's (design §5.2):
//
//   - a candidate holds a non-integer value and an aggregate other than a lone
//     count would see it, or a range predicate could admit it;
//   - a SUM whose partial sums could overflow int64 in some scan order;
//   - an AVG whose float64 partial sums could be inexact.
func (s *bsiAggSource) Aggregate(ctx context.Context) (exec.Row, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	v := s.shape.idx.View()
	cand := s.labelBM()
	onlyCount := true
	for _, k := range s.shape.kinds {
		if k != bsiAggCount {
			onlyCount = false
		}
	}
	if (s.shape.ranged || !onlyCount) && v.HasOthers(cand) {
		return nil, false, nil
	}
	if s.shape.ranged {
		cand = v.Range(cand, s.shape.lo, s.shape.hi)
	}
	var sums bsi.Sums
	haveSums := false
	needSums := func() bsi.Sums {
		if !haveSums {
			sums, haveSums = v.Sum(cand), true
		}
		return sums
	}
	row := make(exec.Row, s.width)
	for i, k := range s.shape.kinds {
		var out expr.Value
		switch k {
		case bsiAggCount:
			out = expr.IntegerValue(int64(v.Count(cand)))
		case bsiAggSum:
			sm := needSums()
			if !sm.NoPartialOverflow() {
				return nil, false, nil
			}
			total, exact := exactInt64(sm)
			if !exact {
				return nil, false, nil
			}
			out = expr.IntegerValue(total)
		case bsiAggAvg:
			sm := needSums()
			if !sm.FloatExact() {
				return nil, false, nil
			}
			if sm.Count == 0 {
				out = expr.Null
				break
			}
			total, exact := exactInt64(sm)
			if !exact {
				return nil, false, nil
			}
			out = expr.FloatValue(float64(total) / float64(sm.Count))
		case bsiAggMin, bsiAggMax:
			lo, hi, ok := v.MinMax(cand)
			switch {
			case !ok:
				out = expr.Null
			case k == bsiAggMin:
				out = expr.IntegerValue(lo)
			default:
				out = expr.IntegerValue(hi)
			}
		}
		row[s.cols[i]] = out
	}
	return row, true, nil
}

// bsiAggregationBuildCount counts the NodeIndexAggregation leaves the planner
// built. It is a process-global diagnostic seam read only by tests.
var bsiAggregationBuildCount atomic.Uint64

// exactInt64 returns s's exact total, with false when it leaves int64
// (bsi.ErrSumOverflow): the caller then declines to the fallback.
func exactInt64(s bsi.Sums) (int64, bool) {
	v, err := s.Int64()
	return v, err == nil
}

// tryBuildBSIAggregation builds a NodeIndexAggregation for p when
// [matchBSIAggregation] admits it on the read path. The fallback is p built by
// the ordinary pipeline, which also installs the output schema the index row
// is laid out by.
func tryBuildBSIAggregation(
	p *ir.EagerAggregation,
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
	// Read path only: a statement that reads a pinned snapshot, whose index
	// proof can hold. A writer's view has no snapshot, so its proof never holds
	// and the leaf would always fall back.
	// A paged build carries no proof: its index answers at the snapshot (D9a).
	if bopts == nil || !bopts.rangeSeekEnabled || !bopts.pinnedRead || bopts.bsiAggSkip == p ||
		(!bopts.idxSnap.guarded() && bopts.idxSnap.paged == nil) {
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.morsel != nil || lw.g == nil {
		return nil, false, nil
	}
	shape, ok := matchBSIAggregation(p, idxMgr, params, bopts.pendingIdx)
	if !ok || !bopts.hints.admitsIndex(shape.nodeVar, shape.label, shape.prop) {
		return nil, false, nil
	}
	prev := bopts.bsiAggSkip
	bopts.bsiAggSkip = p
	fallback, err := buildOperator(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	bopts.bsiAggSkip = prev
	if err != nil {
		return nil, false, err
	}
	cols := make([]int, len(shape.outs))
	for i, out := range shape.outs {
		c, found := schema[out]
		if !found {
			return fallback, true, nil
		}
		cols[i] = c
	}
	bsiAggregationBuildCount.Add(1)
	bopts.hints.claimIndex(shape.nodeVar, shape.label, shape.prop)
	if ps := bopts.idxSnap.paged; ps != nil {
		// Paged engine (task 3455, NOTE 4712): the BSI definition is served by
		// the paged property index on (label, prop); no label bitmap, no proof.
		psrc := &pagedBSIAggSource{
			shape: shape,
			idx:   exec.NewPagedNodeIndex(ps, shape.label, shape.prop, nil),
			cols:  cols,
			width: schemaWidth(schema),
		}
		return exec.NewNodeIndexAggregation(psrc, fallback, "index="+shape.name+" (bsi)"), true, nil
	}
	src := &bsiAggSource{
		shape:   shape,
		labelBM: labelBitmapOf(lw.g, shape.label),
		cols:    cols,
		width:   schemaWidth(schema),
	}
	op := exec.NewNodeIndexAggregation(src, fallback, "index="+shape.name+" (bsi)").
		AtSnapshot(bopts.idxSnap.proof, bopts.idxSnap.startTS)
	return op, true, nil
}

// pagedBSIAggSource is [bsiAggSource] on the paged engine (sprint 382 task
// 3455, NOTE 4712): the aggregates of one BSI shape answered by the paged
// property index on the shape's (label, property) at the reader's snapshot,
// every candidate rechecked (D9a), so the label needs no bitmap.
//
//   - the non-INTEGER guard is [sindex.PropIndex.HasNonInt];
//   - sums, count, min and max of a ranged or value-reading shape are one
//     [sindex.PropIndex.IntAggregate] over [lo, hi] (MinInt64..MaxInt64 when
//     unranged);
//   - a lone unranged count is [sindex.PropIndex.CountRange] over every value.
//
// It declines, exactly as bsiAggSource does, whenever the aggregate cannot be
// answered exactly from INTEGER values, and the fallback pipeline runs.
//
// A pagedBSIAggSource is read-only after construction and owned by its operator.
type pagedBSIAggSource struct {
	shape bsiAggShape
	idx   *exec.PagedPropIndex
	cols  []int
	width int
}

// Aggregate implements [exec.IndexAggregateSource].
func (s *pagedBSIAggSource) Aggregate(ctx context.Context) (exec.Row, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	pidx, ok, err := s.idx.Resolve(ctx)
	if errors.Is(err, exec.ErrPagedIndexUnavailable) {
		// The index cannot be sought at this snapshot (populating, ONLINE
		// after the snapshot started, or dropped): the fallback pipeline
		// answers.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	row := make(exec.Row, s.width)
	if !ok {
		// The label or the property key was never created: the aggregates of an
		// empty set.
		for i, k := range s.shape.kinds {
			if k == bsiAggCount {
				row[s.cols[i]] = expr.IntegerValue(0)
			} else {
				row[s.cols[i]] = expr.Null
			}
		}
		return row, true, nil
	}
	snap := s.idx.Snapshot()
	onlyCount := true
	for _, k := range s.shape.kinds {
		if k != bsiAggCount {
			onlyCount = false
		}
	}
	if !s.shape.ranged && onlyCount {
		n, _, cerr := pidx.CountRange(ctx, nil, nil, snap, math.MaxUint64)
		if cerr != nil {
			return nil, false, cerr
		}
		for i := range s.shape.kinds {
			row[s.cols[i]] = expr.IntegerValue(int64(n))
		}
		return row, true, nil
	}
	others, err := pidx.HasNonInt(ctx, snap)
	if err != nil {
		return nil, false, err
	}
	if others {
		return nil, false, nil
	}
	agg, err := pidx.IntAggregate(ctx, s.shape.lo, s.shape.hi, snap)
	if err != nil {
		return nil, false, err
	}
	sm := agg.Sums
	for i, k := range s.shape.kinds {
		var out expr.Value
		switch k {
		case bsiAggCount:
			out = expr.IntegerValue(int64(sm.Count))
		case bsiAggSum:
			if !sm.NoPartialOverflow() {
				return nil, false, nil
			}
			total, exact := exactIntSum(sm)
			if !exact {
				return nil, false, nil
			}
			out = expr.IntegerValue(total)
		case bsiAggAvg:
			if !sm.FloatExact() {
				return nil, false, nil
			}
			if sm.Count == 0 {
				out = expr.Null
				break
			}
			total, exact := exactIntSum(sm)
			if !exact {
				return nil, false, nil
			}
			out = expr.FloatValue(float64(total) / float64(sm.Count))
		case bsiAggMin, bsiAggMax:
			switch {
			case sm.Count == 0:
				out = expr.Null
			case k == bsiAggMin:
				out = expr.IntegerValue(agg.Min)
			default:
				out = expr.IntegerValue(agg.Max)
			}
		}
		row[s.cols[i]] = out
	}
	return row, true, nil
}

// exactIntSum is [exactInt64] for the paged index's sums: the total and true
// when it fits int64, false when the aggregate must decline to the fallback.
func exactIntSum(s sindex.IntSums) (int64, bool) {
	v, err := s.Int64()
	return v, err == nil
}
