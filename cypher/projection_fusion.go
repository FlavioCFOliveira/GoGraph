package cypher

// projection_fusion.go — one shared [expr.RowContext] per input row for a whole
// projection body (rmp #2658).
//
// # The cost this removes
//
// [buildIRProjection] compiles one independent eval closure per projection item,
// and every closure that lands on the general path builds its OWN row binding
// context (evalRowPooled → populateRowCtx). `RETURN r.a, r.b` therefore resolved
// the SAME relationship twice per row: two mapper resolutions, two
// orientation decisions, two by-handle routing decisions —
// once per column, per row. rmp #2388 made each of those rebuilds cheap; it did
// not make them happen once.
//
// Neither peer pays that cost, and both converged on the same rule
// independently: Memgraph's PropertyLookupEvaluationModeVisitor caches a symbol's
// properties iff property_lookup_counts_by_symbol[sym] > 1, and Neo4j's
// InsertCachedProperties rewrites to CachedProperty iff usageCount > 1 ||
// canGetFromIndex. Both scope the cache strictly to ONE ROW. This file is that
// rule, expressed as a shared context rather than as a per-property cache: a
// content-keyed cache with no per-row boundary is unsound here, because the same
// identity triple can denote a DIFFERENT edge after a delete-and-create inside
// one statement.
//
// # What is fused, and what is deliberately not
//
// Only the items that build a context today are fused. Every fast path in
// [buildIRProjection] — the bare-column lookups, the Variable upgrade, the
// edge/path/VLE reconstruction closures — builds no context and keeps building
// none: fusing them would ADD a context where there was none. Fusion is also
// skipped below two general-path items, because one item's shared context is one
// item's own context.
//
// # Materialisation level: the union, and why fusion can decline
//
// One shared context carries ONE materialisation decision per variable, so the
// level must be the UNION of what every fused item asked for
// ([unionNodeScalarUses]): more eager is always sound, less never is. The union is
// PER VARIABLE, not per body, so a variable no item needs whole stays lazy even
// when another variable in the same row is eager.
//
// That still leaves one case where the union would be sound but WORSE: a body that
// mixes a field extractor with a scalar read of the SAME variable
// (`RETURN type(r) AS t, r.p_str AS s`). rmp #2388 pinned the lazy gate as per
// EXPRESSION, not per query, precisely so the second item there stays lazy;
// collapsing both onto one context would make `r` eager for both. [fusionClass]
// is what keeps that promise: fusion is installed only when the union leaves
// EVERY fused item on the materialisation class it would have had on its own, and
// declines otherwise, falling back to today's per-item contexts. So the win is
// taken where it is free and never paid for with a regression elsewhere.
//
// It is also a correctness net, and one worth naming: had the class check not been
// there, `RETURN keys(n) AS k, n.a AS a` would have fused onto a union carrying
// both needsKeyNames and a value key. [buildPartialNodeValueForFn] handles that
// combination correctly (it loads the real map when both are present), so the
// answer would have stayed right — but only because that function anticipated the
// combination. The class check means fusion never depends on it having done so.

import (
	"reflect"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// projFusionDisabled turns projection fusion off for the plans built while it is
// set. It exists for MEASUREMENT and FALSIFICATION, not for tuning: it is what
// lets one process run both arms of an interleaved A/B over the same binary (so
// the counters below are present in both, and the comparison is not an artefact of
// instrumenting only one side), and it is what lets a test prove a fused oracle
// FAILS on the unfused build.
//
// The sense is inverted — disabled rather than enabled — so the zero value is the
// production setting and no init is needed.
//
// It is read at PLAN BUILD time, so a flip does not reach a plan already in the
// cache: a caller that flips it must use a fresh [Engine] or call
// [Engine.ClearPlanCache].
var projFusionDisabled atomic.Bool

// projFusionCountersOn gates the two counters below.
//
// They are gated rather than unconditional because both sit on a per-ROW path
// that the morsel-parallel tier drives from several worker goroutines at once, so
// an unconditional atomic add would put a contended cache line in the hot loop
// this task exists to speed up — and would then be measured as part of the result.
// Off, each site costs one relaxed load and a branch that predicts perfectly.
//
// Counting is a whole-process property, so a test that enables it must not run in
// parallel with one that reads it.
var projFusionCountersOn atomic.Bool

// projRowCtxBuildCount counts the row binding contexts built for a PROJECTION
// body — one per fused row, or one per general-path ITEM per row when the body is
// not fused. It is the direct oracle for "the context is built once per row": for
// `RETURN r.a, r.b` it must move by 1 per row fused and by 2 per row unfused.
//
// It counts only the projection path. The Filter-predicate and ORDER BY callers of
// evalRowPooled are deliberately excluded, so a query carrying a WHERE clause does
// not blur the projection's own count.
var projRowCtxBuildCount atomic.Uint64

// relRowBindCount counts the CALLS to [buildRelationshipValueFromRow] — each one
// an attempt to resolve one bound relationship into a value, costing a mapper
// resolution pair, an orientation decision and a by-handle
// routing decision. Calls, not successes: a call that refuses the row (no edge
// column, a non-integer cell) is counted too, so the counter can never
// under-report the resolutions a shape performs. It is
// the oracle for "the relationship is resolved once per row" as distinct from "the
// context is built once per row": the two counters would move together under a
// change that merely moved the context build, and separately under one that shared
// the map but re-resolved the entity.
var relRowBindCount atomic.Uint64

// projFusedItemUnboundCount counts the times a FUSED item closure ran with no
// bound context and had to fall back to building its own.
//
// It exists because that fallback is the one thing about this design that could
// silently delete the whole improvement: the closure stays correct when a driver
// forgets to bracket the row, so a regression would be invisible to every
// result-comparing test. Asserting the count is ZERO across the fused shapes is
// how the seam is proved to be reached rather than merely present.
//
// It is ungated, unlike the two counters above, because it must be readable
// without arming instrumentation and because it sits on a path that is not
// supposed to be taken at all.
//
// ONE reachable non-zero case is known and is not a defect: a
// [exec.ColumnarProject] on its CHUNK-input path runs its chunk fillers outside any
// row bracket, and such a filler falls back to the item's eval closure for a source
// cell that is not a resolvable bare NodeID. That path is column-major by
// construction — [exec.ColumnarProject.fillChunkFromChunk] is deliberately not
// bracketed — so the fallback pays exactly what it paid before fusion existed.
var projFusedItemUnboundCount atomic.Uint64

// countProjRowCtxBuild records one projection-path row-context build.
func countProjRowCtxBuild() {
	if projFusionCountersOn.Load() {
		projRowCtxBuildCount.Add(1)
	}
}

// countRelRowBind records one relationship binding materialisation.
func countRelRowBind() {
	if projFusionCountersOn.Load() {
		relRowBindCount.Add(1)
	}
}

// projFusionMinItems is the number of general-path items below which fusion is
// not installed.
//
// Two, because one item's shared context IS that item's own context: installing a
// binder for a single-item projection would add a driver bracket and a level of
// indirection to buy nothing, and would stop that projection being byte-identical
// to the build that preceded this file.
const projFusionMinItems = 2

// fusableProjItem is one general-path projection item, captured during
// [buildIRProjection]'s single pass so the fusion decision can be taken after the
// pass — when every item's analysis is known — without a second walk over the IR.
//
// use is the GATED analysis, i.e. exactly what the item's own closure would hand
// populateRowCtx: nil for a bailed-out or whole-entity item (full eager
// materialisation, unpooled fresh map), non-nil for a provably-scalar one.
type fusableProjItem struct {
	expr ast.Expression
	use  map[string]*nodeScalarUse
	idx  int
	// owned marks an item whose value can carry a variable it loads whole (rmp
	// #3326): its context takes no lazy arena ([evalRowPooledOwned]).
	owned bool
	// fresh marks an item whose plan is a [newRefsRowBindPlan]: its context is
	// built on fresh slots ([rowBindPlan.fresh]).
	fresh bool
	// plan is the item's own bind plan, the one its unfused closure reads. The
	// fused item's unbracketed fallback reads the same plan rather than making
	// a second one from the same inputs, which cost an allocation and a fresh
	// resolution per item per execution (rmp #3329).
	plan *rowBindPlan
}

// projRowBinder is the [exec.RowBinder] that holds one projection body's shared
// per-row context.
//
// # Ownership
//
// Exactly one driver on exactly one goroutine, which is the contract
// [exec.RowBinder] states and [exec.Project] already declared for itself. The
// morsel-parallel tier honours it structurally rather than by convention: it
// rebuilds the entire projection subtree per worker
// ([tryBuildParallelScanProject]'s per-worker factory), so each worker's Project
// carries its own binder over its own [buildOpts] copy. Nothing about the binder
// is registered on buildOpts, so [buildOpts.forWorker] has no sixth eval-time
// field to reset.
//
// # Lifetime
//
// bound is true ONLY between BindRow and ReleaseRow. That is not bookkeeping: it
// is the enforcement. An item closure that finds it false builds its own context
// instead of evaluating against a released — possibly recycled — map. So a driver
// that fails to bracket a row loses the optimisation and cannot lose correctness.
// [projFusedItemUnboundCount] is what stops that fallback being a silent
// regression.
//
// # Why the context is built on FIRST USE, not in BindRow
//
// Because one driver brackets rows whose items usually need no context at all.
// [exec.ColumnarProject]'s row-input arm calls the item closures only as the
// fallback for a cell its unboxed filler cannot take, so building in BindRow would
// have charged every columnar row for a context nothing read — a straight
// regression on a path this change is not even trying to improve. Building on
// first use makes an unused bracket cost two field writes.
type projRowBinder struct {
	// bp carries the row schema, the buildOpts, the graph view and the UNION
	// analysis this struct used to hold as four fields, with every name-keyed
	// question about them resolved once (see cypher/rowbind.go). bp.gated is the
	// `use != nil` test the two arms of contextFor branch on.
	bp     *rowBindPlan
	pooled *pooledRowCtx
	ctx    expr.RowContext
	bound  bool
	// built reports that ctx holds the current row's context.
	built bool
	// owned and fresh are the OR of the fused items' flags (rmp #3326): an owned
	// item forbids the lazy arena, a fresh one the pooled slots.
	owned, fresh bool
	// bopts, params and reg are the execution the items are evaluated for.
	bopts  *buildOpts
	params map[string]expr.Value
	reg    expr.FunctionRegistry
	// items holds what one fused item adds to them, in the order of the body. It is
	// backed by itemsBuf for a body of at most [projFusedItemsInline] items. The
	// projection asks the binder for item i ([projRowBinder.EvalItem]) in place of a
	// closure of its own for each item and execution (rmp #4191).
	items    []fusedItem
	itemsBuf [projFusedItemsInline]fusedItem
}

// fusedItem is one general-path item of a fused projection body.
type fusedItem struct {
	expr ast.Expression
	// bound is the item's direct reference to expr bound to the slots of the shared
	// plan, nil until the item's first bracketed row (rmp #3352): the items share the
	// plan, so its single site reference serves one of them, and each item resolves
	// its own once instead of scanning the plan's program per row.
	bound ast.Expression
	// plan is the item's OWN plan, for a row that no driver bracketed: it carries the
	// item's own analysis, not the fusion union (rmp #3329).
	plan  *rowBindPlan
	idx   int // in the projection
	owned bool
}

// EvalItem evaluates the item at position i of the projection for row. The projection
// operators call it for an item without an evaluator of its own.
func (b *projRowBinder) EvalItem(i int, row exec.Row) (expr.Value, error) {
	// The items are in the order of the projection, so item i is at i or, behind items
	// that are not fused, before it.
	pos := min(i, len(b.items)-1)
	for b.items[pos].idx != i {
		pos--
	}
	return b.evalAt(pos, row)
}

// evalAt evaluates the fused item at pos for row.
func (b *projRowBinder) evalAt(pos int, row exec.Row) (expr.Value, error) {
	it := &b.items[pos]
	if b.bound {
		ctx := b.contextFor(row)
		if it.bound == nil {
			it.bound = b.bp.boundExpr(it.expr)
		}
		return evalRow(b.bopts, it.bound, ctx, b.params, b.reg)
	}
	// No bound context: a driver did not bracket this row. Correct, and
	// counted, because the correctness is exactly what would hide the lost
	// optimisation. See [projFusedItemUnboundCount].
	projFusedItemUnboundCount.Add(1)
	countProjRowCtxBuild()
	if it.owned {
		return evalRowPooledOwned(it.expr, row, it.plan, b.params, b.reg)
	}
	return evalRowPooled(it.expr, row, it.plan, b.params, b.reg)
}

// BindRow opens the shared-context window for row. The context itself is built by
// the first fused item that actually reads one (see [projRowBinder.contextFor]).
func (b *projRowBinder) BindRow(_ exec.Row) { b.bound = true }

// ReleaseRow closes the window and returns the pooled unit, if one was drawn.
func (b *projRowBinder) ReleaseRow() {
	b.bound = false
	b.ctx, b.built = expr.RowContext{}, false
	if b.pooled != nil {
		releaseRowCtx(b.pooled)
		b.pooled = nil
	}
}

// contextFor returns the shared context for the current row, building it on the
// first call within one BindRow/ReleaseRow window and returning the same context
// on every later call in that window. row is the row the driver bound, which is the
// row every item of that bracket is handed.
//
// The pooled unit is drawn on exactly the condition evalRowPooled draws one: a
// non-nil (gated) analysis, which [analyseNodeScalarUse] produces only for
// expressions that cannot retain the context. A nil analysis takes the historical
// fresh-slots eager path, unpooled — and sharing unpooled slots is safe even for
// the expression kinds whose evaluators may retain them, because nothing recycles
// them and no evaluator writes into a [expr.RowContext] (rmp #2653 moved the last
// smuggled key out of it).
func (b *projRowBinder) contextFor(row exec.Row) expr.RowContext {
	if b.built {
		return b.ctx
	}
	countProjRowCtxBuild()
	b.built = true
	if !b.bp.gated || b.fresh {
		b.ctx = buildRowCtxWithUse(row, b.bp)
		return b.ctx
	}
	b.pooled = acquireRowCtx(b.bp.rs.width)
	slots := b.pooled.slotsFor(b.bp.rs.width)
	arena := b.pooled
	if b.owned {
		arena = nil
	}
	populateRowCtx(slots, row, b.bp, arena)
	b.ctx = expr.NewRowContext(b.bp.rowLayout(), slots)
	return b.ctx
}

// fusionClass is the materialisation class [populateRowCtx] selects for one bound
// variable from its [nodeScalarUse]. Fusion is admitted only when the union leaves
// every item on the class it had alone, so this function must mirror that
// selection exactly — it is the one place the two are allowed to know about each
// other.
type fusionClass uint8

const (
	// fusionClassEager — full eager materialisation: a nil use, or needsWholeNode.
	// The value may escape whole into a result row.
	fusionClassEager fusionClass = iota
	// fusionClassPartialFn — a concrete partial entity built for a field extractor
	// (id/type/labels/keys/startNode/endNode), which type-switches on a concrete
	// value and so cannot be served lazily.
	fusionClassPartialFn
	// fusionClassLazy — on-demand scalar reads through a lazy entity value.
	fusionClassLazy
)

// classOf reports the materialisation class of use, mirroring the branch order in
// [populateRowCtx] / [upgradeNodeIDToValuePartial].
func classOf(use *nodeScalarUse) fusionClass {
	switch {
	case use == nil || use.needsWholeNode:
		return fusionClassEager
	case use.hasScalarFnNeed():
		return fusionClassPartialFn
	default:
		return fusionClassLazy
	}
}

// unionNodeScalarUses merges the per-item gated analyses into the ONE analysis a
// shared context can carry, or reports that no union is admissible.
//
// The result is (nil, true) — a fully eager shared context — when EVERY item is
// already fully eager, which is a pure win: one eager map per row in place of one
// per item, with no item's level changed. It is (nil, false) when the items
// DISAGREE (some eager, some scalar), because the only sound union is then the
// eager one and that would demote the scalar items.
//
// Otherwise every item carries a non-nil analysis and the merge is per variable:
// value keys and presence keys unioned, every need flag OR-ed. The merged
// [nodeScalarUse] values are FRESH — the inputs come from [nodeScalarUseMemo],
// whose entries are shared across every execution of a cached plan and are
// immutable by contract ([TestNodeScalarUseMemoValueIsNotMutated]); mutating one
// here would corrupt every later execution.
func unionNodeScalarUses(items []fusableProjItem) (map[string]*nodeScalarUse, bool) {
	eager, scalar := 0, 0
	for i := range items {
		if items[i].use == nil {
			eager++
		} else {
			scalar++
		}
	}
	switch {
	case scalar == 0:
		return nil, true // every item is already eager: share one eager context
	case eager > 0:
		return nil, false // mixed: the sound union would demote the scalar items
	}

	out := make(map[string]*nodeScalarUse, len(items[0].use))
	for i := range items {
		for name, u := range items[i].use {
			m, ok := out[name]
			if !ok {
				m = &nodeScalarUse{
					keys:         make(map[string]struct{}, len(u.keys)),
					presenceKeys: make(map[string]struct{}, len(u.presenceKeys)),
					// nodeRefOnly is AND-ed, not OR-ed (rmp #3198): the shared
					// context may bind the raw id only when EVERY item that names
					// the variable reads it as a reference.
					nodeRefOnly: u.nodeRefOnly,
					// pathLengthOnly is AND-ed for the same reason (rmp #3335):
					// a length-only path answers length() and nothing else.
					pathLengthOnly: u.pathLengthOnly,
				}
				out[name] = m
			} else {
				m.nodeRefOnly = m.nodeRefOnly && u.nodeRefOnly
				m.pathLengthOnly = m.pathLengthOnly && u.pathLengthOnly
			}
			for k := range u.keys {
				m.keys[k] = struct{}{}
			}
			for k := range u.presenceKeys {
				m.presenceKeys[k] = struct{}{}
			}
			m.needsLabels = m.needsLabels || u.needsLabels
			m.needsIDOnly = m.needsIDOnly || u.needsIDOnly
			m.needsType = m.needsType || u.needsType
			m.needsEndpoint = m.needsEndpoint || u.needsEndpoint
			m.needsLabelList = m.needsLabelList || u.needsLabelList
			m.needsKeyNames = m.needsKeyNames || u.needsKeyNames
			m.needsWholeNode = m.needsWholeNode || u.needsWholeNode
			m.keyReads += u.keyReads
		}
	}
	// C1 reconciliation, on the SAME terms [analyseNodeScalarUse] applies it: a key
	// that is a value use in ANY item is value-needed for the shared context, so it
	// leaves presenceKeys. Then re-intern the presence table, because the key set it
	// is indexed by is the merged one and the per-item tables cannot answer for it.
	for _, m := range out {
		m.finishPrefetch()
		for k := range m.presenceKeys {
			if _, alsoValue := m.keys[k]; alsoValue {
				delete(m.presenceKeys, k)
			}
		}
		m.internPresenceMaps()
	}
	return out, true
}

// fusionPreservesEveryItem reports whether sharing union would leave every item on
// the materialisation class and the presence-key treatment it has on its own.
//
// Two things can differ, and both are performance rather than correctness:
//
//   - CLASS. A field extractor over `r` in one item forces a concrete partial
//     value, which would demote a lazy scalar read of `r` in another item. This is
//     the rmp #2388 per-expression promise, and it is the reason this function
//     exists.
//   - PRESENCE PROMOTION. A key read only as `IS NULL` in one item but for its
//     value in another becomes value-needed under C1, replacing a kind-gated
//     storage presence check with a value read.
//
// A nil union (the all-eager case) preserves every item by construction: each item
// was already eager.
func fusionPreservesEveryItem(union map[string]*nodeScalarUse, items []fusableProjItem) bool {
	if union == nil {
		return true
	}
	for i := range items {
		for name, u := range items[i].use {
			m, ok := union[name]
			if !ok {
				return false // unreachable: the union is built from these very maps
			}
			if classOf(m) != classOf(u) {
				return false
			}
			for k := range u.presenceKeys {
				if _, stillPresence := m.presenceKeys[k]; !stillPresence {
					return false
				}
			}
		}
	}
	return true
}

// newProjRowBinder decides whether the general-path items of one projection body
// can share a context and, when they can, returns the binder that evaluates them. It
// returns nil to leave the body exactly as the single pass built it.
//
// rs is the shared schema snapshot the per-item closures were built against; every
// general-path item in one body resolves against the same input layout, because
// buildIRProjection does not touch the schema map until after the pass.
func newProjRowBinder(
	siteKey any,
	items []fusableProjItem,
	rs rowSchema,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) *projRowBinder {
	if len(items) < projFusionMinItems || projFusionDisabled.Load() {
		return nil
	}
	union, ok := bopts.fusionUnion(siteKey, items)
	if !ok {
		return nil
	}
	// Keyed, so an execution of a cached plan reuses the binding program an
	// earlier one resolved (rmp #3329). The key is distinct from every item's own
	// key: the fused plan binds the union analysis, not any one item's.
	var bindKey any
	if siteKey != nil {
		bindKey = projFusionKey{site: siteKey}
	}
	b := &projRowBinder{bp: newKeyedRowBindPlan(bindKey, rs, bopts, g, union), bopts: bopts, params: params, reg: reg}
	b.items = b.itemsBuf[:0]
	if len(items) > len(b.itemsBuf) {
		b.items = make([]fusedItem, 0, len(items))
	}
	for i := range items {
		it := &items[i]
		b.owned = b.owned || it.owned
		b.fresh = b.fresh || it.fresh
		// The plan of the item is the one it was given in the pass, with the same
		// schema snapshot, analysis and freshness (rmp #3329).
		plan := it.plan
		if plan == nil {
			if it.fresh {
				plan = newRefsRowBindPlan(nil, rs, bopts, g, it.use)
			} else {
				plan = newRowBindPlan(rs, bopts, g, it.use)
			}
		}
		b.items = append(b.items, fusedItem{expr: it.expr, plan: plan, idx: it.idx, owned: it.owned})
	}
	return b
}

// projFusionKey names a projection body's fused bind plan in the plan-cache
// entry's program memo (rmp #3329): site is the body's layout key, its first
// item. A distinct type, so the fused plan never shares a key with an item's own.
type projFusionKey struct {
	site any
}

// fusionUnionEntry is one memoised fusion decision for a projection body: the
// per-item analyses it was derived from, the union [unionNodeScalarUses] built
// from them, and whether the body may fuse at all. Immutable once stored.
type fusionUnionEntry struct {
	uses  []map[string]*nodeScalarUse
	union map[string]*nodeScalarUse
	ok    bool
}

// fusionUnion returns [unionNodeScalarUses] of items and whether the body may fuse
// (the union exists and [fusionPreservesEveryItem] holds), answered from the
// plan-cache entry's layout memo when an earlier execution derived it from the
// same analyses (rmp #3329).
//
// # Why it is memoised
//
// The union was rebuilt on every execution — fresh maps and fresh
// [nodeScalarUse] values — so the fused bind plan, whose program reuse compares
// those value POINTERS ([bindProgram.reusableFor]), could never reuse a program
// and resolved afresh every time. Measured at 8 workers on the Portal BASE point
// lookups: unionNodeScalarUses 0.60 s and the fresh resolution 0.48 s of a 30.9 s
// profile. A stable union is what lets the existing program memo serve the plan.
//
// # Why reuse is exact
//
// The decision is a pure function of the per-item analyses, which are immutable
// ([nodeScalarUseMemo]). A stored entry is reused only when every item's analysis
// has the same variables bound to the same [nodeScalarUse] pointers as the ones it
// was derived from ([sameScalarUses]); anything else is derived afresh, exactly as
// before. A stored union is read-only for every consumer, as the per-item
// analyses already are.
//
// # Concurrency and bound
//
// Safe for concurrent use: entries are published once with LoadOrStore and never
// overwritten. At most [layoutMemoMaxEntries] bodies per plan; past it every
// execution derives afresh.
func (b *buildOpts) fusionUnion(siteKey any, items []fusableProjItem) (map[string]*nodeScalarUse, bool) {
	var lm *layoutMemo
	if b != nil {
		lm = b.layoutMemo
	}
	if lm == nil || siteKey == nil {
		union, ok := unionNodeScalarUses(items)
		return union, ok && fusionPreservesEveryItem(union, items)
	}
	if v, ok := lm.fusion.Load(siteKey); ok {
		//nolint:forcetypeassert // the fusion map is unexported and only ever stores *fusionUnionEntry
		e := v.(*fusionUnionEntry)
		if e.matches(items) {
			if lm.counting {
				lm.fusionHits.Add(1)
			}
			return e.union, e.ok
		}
	}
	union, ok := unionNodeScalarUses(items)
	ok = ok && fusionPreservesEveryItem(union, items)
	if lm.fusionEntries.Load() < layoutMemoMaxEntries {
		uses := make([]map[string]*nodeScalarUse, len(items))
		for i := range items {
			uses[i] = items[i].use
		}
		if _, loaded := lm.fusion.LoadOrStore(siteKey, &fusionUnionEntry{uses: uses, union: union, ok: ok}); !loaded {
			lm.fusionEntries.Add(1)
		}
	}
	return union, ok
}

// matches reports whether e was derived from exactly the analyses of items.
func (e *fusionUnionEntry) matches(items []fusableProjItem) bool {
	if len(e.uses) != len(items) {
		return false
	}
	for i := range items {
		if !sameScalarUses(e.uses[i], items[i].use) {
			return false
		}
	}
	return true
}

// sameScalarUses reports whether a and b are both nil, or both non-nil and bind
// the same names to the same [nodeScalarUse] pointers. Pointer equality suffices
// because the analyses are immutable once memoised.
func sameScalarUses(a, b map[string]*nodeScalarUse) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	// The analyses come from the entry's memo, so a stored decision is normally
	// compared with the very map it was derived from: one pointer test then
	// answers without walking it (rmp #3338).
	if sameMap(a, b) {
		return true
	}
	for name, u := range a {
		if w, ok := b[name]; !ok || w != u {
			return false
		}
	}
	return true
}

// sameMap reports whether a and b are one map, or both nil. It does not look at the
// entries.
func sameMap[V any](a, b map[string]V) bool {
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// projFusableInline is the number of general-path items a projection body
// collects for the fusion decision without allocating (rmp #3338).
const projFusableInline = 8

// projFusedItemsInline is the number of fused items a [projRowBinder] holds without an
// allocation of their own (rmp #3345).
const projFusedItemsInline = 6
