package cypher

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/exprseam"
)

// This file holds the PLAN-TIME resolution of the per-row binding ladder that
// [populateRowCtx] runs — the ladder itself stays in api.go beside the helpers it
// calls.
//
// # What it replaces
//
// populateRowCtx used to answer, for EVERY variable of EVERY row, up to seven
// name-keyed map questions: is this name a chained path, a VLE path, a VLE
// relationship list, a relationship variable, an aggregate scalar column, a
// projection-alias scalar column, and does the expression reference it at all.
// Every one of those is fixed for the whole execution — they are properties of
// the PLAN — yet each was re-asked per row with a string key, so the answer cost
// a hash and a probe rather than a load.
//
// Measured on examples/26_social_scale_bench at its own default scale (50 000
// users) at commit f62a3c83, with -nodefraction=0: those seven lines accounted
// for 9.84 s of a 100.39 s profile, and runtime.mapaccess2_faststr reached from
// populateRowCtx alone was 9.04 s — 63.62 % of every mapaccess2_faststr sample in
// the process. See docs/benchmarks/ for the raw artefacts.
//
// # When the resolution is taken
//
// A plan is resolved once the subtree whose rows it reads is complete, and no
// earlier: at the next SCOPE BOUNDARY of the build, or at its first row when no
// boundary follows it. Every plan made is logged on [buildOpts.pendingBindPlans],
// and [buildOpts.flushBindPlans] resolves the log at each boundary:
//
//   - the end of a plain-Apply inner arm — the *ir.Apply case of buildOperator,
//     [tryBuildHashJoin] and [tryBuildIndexNestedLoopJoin] — before the arm's
//     metadata columns are rebased by the outer width;
//   - the end of a Projection or EagerAggregation, before the facts of the names
//     that leave scope are dropped ([buildOpts.endScope]);
//   - the end of a SemiApply, AntiSemiApply, RollUpApply or FOREACH body, and of
//     a UNION branch, before the facts of the enclosing scope are restored
//     ([buildOpts.restoreScopeFacts]).
//
// It cannot be taken EARLIER, in [newRowSchema], because a plan is made while the
// subtree it sits in is still being built. It must not be taken LATER, because
// each boundary rewrites the maps it resolves from for the benefit of the
// operators built after it, never before it:
//
//   - The rebase shifts the metadata an inner arm registered so that operators
//     ABOVE the join address it in the combined outer||inner row. A plan made
//     INSIDE the arm runs on inner-only rows, so resolving it after the rebase
//     reconstructed its relationships from the wrong slot:
//     `WITH 1 AS one MATCH (a)-[r {s: 'a'}]->(b)` matched nothing (rmp #2907).
//     The rebase itself is not optional — Match8 [3] returned NULL without it —
//     it is simply for the other side.
//   - Four of these maps are keyed by variable NAME, and one query may bind the
//     same name in two scopes: WITH ends the scope of every variable it does not
//     project, and a later clause may introduce the name afresh (openCypher 9,
//     WITH). A plan resolved after the later binding read the later variable's
//     facts: `MATCH (x:N {k: 'a'}) WITH 1 AS one … UNWIND [1] AS x` tagged the
//     earlier x as a scalar, so the `x.k = 'a'` filter below the WITH stopped
//     reading x as a node and matched nothing (rmp #2906). In the other
//     direction a fact that outlived its scope was inherited by the next binder
//     of the name — `MATCH ()-[x]->() WITH 1 AS one UNWIND [1] AS x RETURN x`
//     reconstructed the integer 1 as a relationship and returned null. The facts
//     are therefore scoped exactly as the schema is: dropped where their names
//     leave scope, restored where the schema is restored, and read by each plan
//     while they still describe its own binding.
//
// rmp #2864 found the collision between the two branches of a UNION, in
// edgeVarMeta: both branches bound `r` with opposite directions, the later
// registration overwrote the earlier, and one row came back where two were
// required. Each UNION branch is now a scope of its own, so that shape no longer
// collides. A re-registration of one name inside ONE scope would still
// overwrite; for the relationship direction it stays guarded where the #2864 cure
// put it: the direction fact is demoted to [relDirUnresolved] by
// [demoteRelDirOnDisagreement] at registration time, so a disagreeing pair is
// never asserted in the first place.
//
// The two builders that run at execution time — the morsel-parallel scan/project
// factory and the parallel pre-aggregation factory — build against
// [buildOpts.forWorker], which nils every one of these maps and the log, so each
// worker populates and resolves its own; subquery bodies build against
// [buildOpts.forSubquery], which carries none of them.
//
// # Concurrency
//
// A plan is resolved at most once, under its own mutex, into a [bindProgram]
// that is READ-ONLY afterwards and published through an atomic pointer. It is normally resolved on the building goroutine, at a boundary;
// a plan no boundary follows is resolved by its first row. That is what makes it safe for the closure holding it to be called
// from several goroutines at once — which the parallel scan/project tier and the
// parallel hash join both do.

// bindKind is the set of plan-time facts that hold for ONE variable of a row.
//
// It is a SET, not an enumeration, because the ladder is not a disjunction: a
// name can be registered in more than one of these maps, and the original code
// fell THROUGH from an entity kind whose reconstruction failed to the scalar
// kinds below it. Collapsing the ladder to a single "kind" would silently drop
// that fall-through.
type bindKind uint16

const (
	// bindPathChain — bopts.pathVarChain holds the name.
	bindPathChain bindKind = 1 << iota
	// bindPathVLE — bopts.pathVarMeta holds the name.
	bindPathVLE
	// bindVLERel — bopts.vleRelMeta holds the name.
	bindVLERel
	// bindEdge — bopts.edgeVarMeta holds the name.
	bindEdge
	// bindScalarCol — bopts.scalarCols holds the name.
	bindScalarCol
	// bindProjAliasScalarCol — bopts.projAliasScalarCols holds the name.
	bindProjAliasScalarCol
	// bindScalarUsed — the closure's scalarUse analysis names this variable.
	// Only ever set on a GATED plan (scalarUse != nil); on an ungated plan the
	// per-row path never asks the question, so recording an answer would be a
	// fact nothing reads.
	bindScalarUsed
	// bindNodeOfDelete — the statement deletes, and the name holds a node by its
	// id in this scope ([buildOpts.bindsNodeOfDelete]).
	bindNodeOfDelete
	// bindScannedNode — an integer in the column is known to name a node of the
	// snapshot ([buildOpts.scannedNodes]), so no row asks the store.
	bindScannedNode
)

// bindEntityKinds is the subset whose reconstruction can FAIL and fall through to
// the scalar kinds below it. Testing the mask once skips four branches for the
// overwhelmingly common plain-node variable.
const bindEntityKinds = bindPathChain | bindPathVLE | bindVLERel | bindEdge

// bindScalarPassThrough is the subset whose row cell is forwarded unchanged. The
// two are distinct sets at BUILD time, by the operator that made the column, but the
// per-row action they select is the same one, so the row path tests them together.
const bindScalarPassThrough = bindScalarCol | bindProjAliasScalarCol

// bindMeta carries the metadata a resolved entity binding needs, taken by VALUE
// from its map at resolution time.
//
// It is behind a pointer on [boundVar], owned by its program and read-only once
// the program is published ([bindMeta.owned]): only a variable that
// is actually registered in one of the four entity maps allocates one, so the
// walk a plain scan carries stays 48 bytes per variable instead of ~200. The four
// live in one struct rather than four fields because the kinds are disjoint in
// every plan shape observed, so a second allocation would buy nothing.
type bindMeta struct {
	chain  pathChainInfo
	path   pathVarInfo
	vleRel vleRelInfo
	edge   edgeVarInfo
}

// boundVar is one variable of the row, with every plan-time question about it
// already answered: its column, the set of maps that hold its name, the metadata
// those maps carried, and its entry in the closure's scalar-use analysis.
//
// The variable's position in the walk is also its slot in the [expr.RowContext]
// the plan builds: the plan's row schema names slot i after vars[i].name, so the
// per-row path stores by index and never by name (rmp #2876).
type boundVar struct {
	name string
	// meta is nil unless kind&bindEntityKinds != 0.
	meta *bindMeta
	// use is scalarUse[name] on a gated plan, and nil on an ungated one. It is
	// the value, not merely the membership: the membership is kind&bindScalarUsed,
	// and the two differ, because a key may be present with a nil value.
	use  *nodeScalarUse
	col  int
	kind bindKind
}

// bindProgram is the EXECUTION-INDEPENDENT half of a [rowBindPlan] (rmp #3098,
// step S3 of docs/design-plan-pure-separation.md): the resolved walk and the
// [expr.RowLayout] named after it. Nothing in it refers to a graph view, a
// parameter map or a build — those stay on the per-execution [rowBindPlan] — so
// one program can serve every execution whose resolution would produce it.
//
// A program reaches other executions only through the plan-cache entry's
// [layoutMemo]. [bindProgram.reusableFor] decides reuse by recomputing the
// resolution and comparing it — entity metadata included, element by element
// (rmp #3338) — so a reused program is the one the execution would have
// resolved, not merely a plausible one. The entity metadata a program holds is
// its own copy ([bindMeta.owned]), never a slice shared with a build's maps.
//
// # Concurrency
//
// Immutable once published: rs and vars are written before the program is
// stored on any [rowBindPlan] or in any memo, and never afterwards. rs, the
// [boundVar] slice and the [nodeScalarUse] values its entries point at are
// read-only for every consumer. layout is built lazily and published through an
// atomic pointer by [bindProgram.rowLayout]. Safe for concurrent use by any
// number of goroutines and executions.
type bindProgram struct {
	rs   rowSchema
	vars []boundVar
	// layout names the slots of every [expr.RowContext] built from this
	// program: slot i is vars[i].name. It is built by the first ROW that needs
	// it, never at a scope boundary: a boundary resolves every plan of its
	// scope, including the many a columnar or pushed-down shape never runs a row
	// through, and building a layout for each of those cost two allocations per
	// plan per execution (measured on bench/cypher_scale BenchmarkFilterProject:
	// +9 allocs/op). A shared program builds it once for every execution.
	layout atomic.Pointer[expr.RowLayout]
	// bound holds the expressions evaluated against this program's rows with
	// their variable references bound to the layout's slots (rmp #3348); see
	// [bindProgram.boundEntry]. Each entry is published once and immutable.
	bound [boundExprCap]atomic.Pointer[boundExprEntry]
	// boundScans counts the scans of bound ([bindProgram.boundEntry]). A plan
	// scans once per evaluation site, on its first row, never per row (rmp
	// #3352).
	boundScans atomic.Int64
	// use is the analysis the program was resolved with, and sheet the layout it shares
	// with the programs resolved beside it; nil for a program resolved by a row. See
	// [bindSheet].
	use   map[string]*nodeScalarUse
	sheet *bindSheet
	gated bool
}

// bindSheet stands for one resolution of every variable of a layout: the programs that
// one flush resolved over the same walk have the same sheet, and so the same column,
// kind and entity metadata for each variable (rmp #3381). They differ in the analysis of
// their expression alone.
//
// A projection has one plan for each item, and another for the items together. Each
// used to compare every variable of the row with the maps of the build, at every
// execution: 15 % of a lookup with two hops and five items. Nothing changes the maps
// during a flush, so when one program of a sheet has been compared in full, the others
// are what the maps would give, too ([rowBindPlan.stored]).
//
// Immutable once a program that holds it is published.
type bindSheet struct{ walk schemaWalk }

// sameWalk reports whether a and b are the same walk, not merely equal ones. The memo
// hands every execution the walk that it stored.
func sameWalk(a, b schemaWalk) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// sheetOf returns the sheet of a program that is resolved now over walk, or nil outside a
// flush, where nothing ties it to other programs.
func (b *buildOpts) sheetOf(walk schemaWalk) *bindSheet {
	if !b.flushing {
		return nil
	}
	if b.bindSheet == nil || !sameWalk(b.bindSheet.walk, walk) {
		b.bindSheet = &bindSheet{walk: walk}
	}
	return b.bindSheet
}

// boundExprCap bounds how many expressions one program binds. A build site
// evaluates one expression per program, except a fused projection, which
// evaluates each of its items against one program; a program a [layoutMemo]
// key shares between sites serves one per site. An expression past the bound
// keeps the name lookup.
const boundExprCap = 8

// boundExprEntry pairs an expression with its bound form.
type boundExprEntry struct {
	src, dst ast.Expression
}

// boundEntry returns the entry pairing e with its variable references bound to
// the slots of the program's layout (internal/exprseam.Bind), binding it on
// its first use and returning the stored entry afterwards, or nil when every
// entry holds another expression. It scans the entries, one atomic load and
// one comparison each, so it is called once per evaluation site — by
// [rowBindPlan.bindSite] and by a fused projection item — never per row (rmp
// #3352). The bound form evaluates exactly as e does against any context;
// against this program's contexts it reads each variable without a name
// lookup.
//
// Safe for concurrent use: two goroutines binding the same e at once both
// build a form, the CompareAndSwap keeps one, and the two are equivalent.
func (prog *bindProgram) boundEntry(e ast.Expression) *boundExprEntry {
	prog.boundScans.Add(1)
	var mine *boundExprEntry
	for i := range prog.bound {
		b := prog.bound[i].Load()
		if b == nil {
			if mine == nil {
				mine = &boundExprEntry{src: e, dst: exprseam.Bind(e, prog.rowLayout())}
			}
			if prog.bound[i].CompareAndSwap(nil, mine) {
				return mine
			}
			b = prog.bound[i].Load()
		}
		if b.src == e {
			return b
		}
	}
	return nil
}

// reusableFor reports whether resolving p now would produce exactly prog. It
// performs the resolution's map lookups and compares each [boundVar] — name,
// column, kind set and scalar-use entry — and, for a variable with an entity
// binding, the whole [bindMeta] the maps carry now against the one the program
// holds (rmp #3338): the column coordinates, the relationship type lists, the
// path segments and steps. It allocates nothing. The row layout is a function of
// the walk's names in order, which the per-variable comparison covers.
func (prog *bindProgram) reusableFor(p *rowBindPlan) bool {
	walk := p.rs.walk
	if prog.gated != p.gated || prog.rs.width != p.rs.width || len(prog.vars) != len(walk) {
		return false
	}
	for i, w := range walk {
		v, meta := resolveBoundVar(w, p.bopts, p.scalarUse)
		pv := &prog.vars[i]
		if v.name != pv.name || v.col != pv.col || v.kind != pv.kind || v.use != pv.use {
			return false
		}
		if v.kind&bindEntityKinds != 0 && (pv.meta == nil || !meta.equal(pv.meta)) {
			return false
		}
	}
	return true
}

// equal reports whether m and o carry the same entity metadata, element by
// element. It allocates nothing.
func (m *bindMeta) equal(o *bindMeta) bool {
	return m.chain.equal(&o.chain) && m.path.equal(&o.path) &&
		m.vleRel.equal(&o.vleRel) && m.edge.equal(&o.edge)
}

// owned returns a copy of m whose steps and segments share no backing array with the
// build maps it was read from (rmp #3338). A program is published to the plan-cache
// entry's memo and read by later executions, while the build that resolved it
// goes on rewriting its maps — the Apply-arm rebase shifts pathVarChain steps in
// place (hash_join_plan.go) — so the program must own what it reads. The lists of
// relationship types are shared: they are those of the plan, which nothing changes, and a
// copy for every item of a projection grows with the items times the types (rmp #4048).
func (m *bindMeta) owned() bindMeta {
	c := *m
	c.chain.steps = slices.Clone(c.chain.steps)
	c.path.segments = slices.Clone(c.path.segments)
	c.path.leadingSteps = slices.Clone(c.path.leadingSteps)
	return c
}

func (a *pathChainInfo) equal(b *pathChainInfo) bool {
	return a.leadingCol == b.leadingCol && slices.Equal(a.steps, b.steps)
}

func (a *pathVarInfo) equal(b *pathVarInfo) bool {
	if a.edgeType != b.edgeType || a.listCol != b.listCol ||
		!slices.Equal(a.leadingSteps, b.leadingSteps) || len(a.segments) != len(b.segments) {
		return false
	}
	for i := range a.segments {
		x, y := &a.segments[i], &b.segments[i]
		if x.edgeType != y.edgeType || x.listCol != y.listCol || !slices.Equal(x.acceptedTypes, y.acceptedTypes) {
			return false
		}
	}
	return true
}

func (a *vleRelInfo) equal(b *vleRelInfo) bool {
	return a.edgeType == b.edgeType && a.listCol == b.listCol && slices.Equal(a.acceptedTypes, b.acceptedTypes)
}

func (a *edgeVarInfo) equal(b *edgeVarInfo) bool {
	return a.edgeType == b.edgeType && a.srcCol == b.srcCol && a.edgeCol == b.edgeCol &&
		a.dstCol == b.dstCol && a.dir == b.dir && a.dirCol == b.dirCol &&
		slices.Equal(a.acceptedTypes, b.acceptedTypes)
}

// rowLayout returns the program's [expr.RowLayout], building it on first use.
// Two goroutines racing on the first row may both build one; the
// CompareAndSwap keeps exactly one, and the two are identical anyway, since
// both derive from the same immutable walk. Afterwards the cost is one atomic
// load.
func (prog *bindProgram) rowLayout() *expr.RowLayout {
	if l := prog.layout.Load(); l != nil {
		return l
	}
	l := newProgramLayout(prog)
	if !prog.layout.CompareAndSwap(nil, l) {
		return prog.layout.Load()
	}
	return l
}

// rowBindPlan is one row-context-building closure's binding ladder for ONE
// execution: the inputs of the resolution, the execution's graph view and build
// options, and — once resolved — the [bindProgram] its rows read. See the file
// comment for why the resolution is deferred and why that is sound.
//
// It is the per-execution BINDING of rmp #3098: everything execution-bound
// (g, bopts, the schema snapshot it was built against) lives here, and
// everything a later execution could share lives on the program.
//
// # Concurrency
//
// Safe for concurrent use by any number of goroutines once constructed. Every
// field but prog, mu and nextPending is written only by [newKeyedRowBindPlan].
// prog is published once, under mu, by [rowBindPlan.program]; its atomic store
// is the happens-before edge for every reader of the program. nextPending is
// build-time state of the goroutine that owns bopts.
type rowBindPlan struct {
	rs        rowSchema
	bopts     *buildOpts
	g         *lpg.ReadView[string, float64]
	scalarUse map[string]*nodeScalarUse
	// key names this plan's build site in the plan-cache entry's program memo
	// (bopts.layoutMemo). nil when the build carries no memo or the site is
	// not keyed, and the program is then always resolved afresh.
	key any
	// prog is the resolved program, nil until the first resolution. A plain
	// atomic load on the row path: no sync.Once, whose Do needs a func value
	// that escapes and would cost an allocation per plan per execution.
	// TestRowBindPlan_ResolvedIsAllocationFree pins that the read stays free.
	prog atomic.Pointer[bindProgram]
	mu   sync.Mutex
	// nextPending links the plans of bopts' bind-plan log, newest first; see
	// [buildOpts.flushBindPlans]. An intrusive link, so logging a plan costs no
	// allocation.
	nextPending *rowBindPlan
	// site is the evaluation site's direct reference to its bound expression
	// (rmp #3352): the entry [rowBindPlan.boundExpr] serves, published once by
	// [rowBindPlan.bindSite] on the site's first row. Every build site but a
	// fused projection evaluates one expression per plan; a second expression
	// on one plan is served by bindSite.
	site atomic.Pointer[boundExprEntry]
	// gated mirrors scalarUse != nil, hoisted out of the per-variable loop.
	gated bool
	// fresh marks a plan made by [newRefsRowBindPlan]: gated only to omit the
	// variables its expression never names, every named one loaded whole. Its
	// contexts are built on freshly allocated slots, never on a pooled unit, so
	// it behaves exactly as the ungated plan it replaces for an expression whose
	// evaluator may retain the context (rmp #3326).
	fresh bool
}

// newRowBindPlan freezes the inputs of one row-context-building closure into a
// plan and logs it on bopts. It resolves NOTHING: the subtree it sits in is still
// being built when this is called, so the next scope boundary — or, failing one,
// the first row — resolves it (see the file comment).
//
// rs, bopts, g and scalarUse are exactly the four values the closure used to
// carry separately and hand to populateRowCtx on every row.
func newRowBindPlan(rs rowSchema, bopts *buildOpts, g *lpg.ReadView[string, float64], scalarUse map[string]*nodeScalarUse) *rowBindPlan {
	return newKeyedRowBindPlan(nil, rs, bopts, g, scalarUse)
}

// newKeyedRowBindPlan is [newRowBindPlan] for a build site that may reuse a
// program resolved by an earlier execution of the same cached plan (rmp #3098).
// key must identify the site within the plan — a plan node or AST pointer
// reachable from the plan-cache entry — and is used only when bopts carries the
// entry's [layoutMemo]. A key shared by two sites is harmless: reuse is decided
// by [bindProgram.reusableFor], never by the key alone.
func newKeyedRowBindPlan(key any, rs rowSchema, bopts *buildOpts, g *lpg.ReadView[string, float64], scalarUse map[string]*nodeScalarUse) *rowBindPlan {
	p := bopts.allocBindPlan()
	if scalarUse != nil && len(rs.walk) > pruneColumnsMin && len(scalarUse) < len(rs.walk) {
		if stored := bopts.storedLayout(key, rs, scalarUse); stored != nil {
			rs = *stored
		} else {
			rs = rs.only(scalarUse)
		}
	}
	p.rs, p.bopts, p.g, p.scalarUse, p.gated = rs, bopts, g, scalarUse, scalarUse != nil
	if bopts != nil {
		if bopts.layoutMemo != nil {
			p.key = key
		}
		p.nextPending = bopts.pendingBindPlans
		bopts.pendingBindPlans = p
	}
	return p
}

// only returns the part of rs with the names of use. A gated plan reads no other, and each
// item of a projection has a plan: a layout of the whole row for every one of them grows
// with the items times the columns (rmp #4048).
func (rs rowSchema) only(use map[string]*nodeScalarUse) rowSchema {
	walk := make(schemaWalk, 0, len(use))
	for name := range use {
		if col, ok := rs.cols[name]; ok {
			walk = append(walk, schemaBinding{name: name, col: col})
		}
	}
	slices.SortFunc(walk, func(a, b schemaBinding) int {
		return cmp.Or(a.col-b.col, strings.Compare(a.name, b.name))
	})
	return rowSchema{cols: rs.cols, walk: walk, width: len(walk)}
}

// storedLayout returns the layout [rowSchema.only] would make of rs for use, from the
// program stored for key when that one was narrowed from the same snapshot for the same
// analysis, or nil. Without it each execution made and sorted the layout of each item
// again (rmp #3381).
func (b *buildOpts) storedLayout(key any, rs rowSchema, use map[string]*nodeScalarUse) *rowSchema {
	if b == nil || b.layoutMemo == nil || key == nil {
		return nil
	}
	prog := b.layoutMemo.program(key)
	if prog == nil || !sameMap(prog.rs.cols, rs.cols) || !sameMap(prog.use, use) {
		return nil
	}
	return &prog.rs
}

// allocBindPlan returns a zero [rowBindPlan] for this build (rmp #3345).
//
// A build of a cached plan makes the same handful of plans on every execution —
// six on an indexed point lookup — and each used to be its own heap object. When
// the plan-cache entry has recorded how many an execution makes
// ([layoutMemo.bindPlanHint], read into bindPlanHint), the first plan of the build
// allocates ONE slab sized for all of them and every later plan takes the next
// slot; a build that outruns the hint, and every build without one, allocates
// plans one by one as before.
//
// # Why a slab is exact
//
// A slot is a fresh zero value, used by exactly one plan, and never handed out
// twice: the slab only advances, and a new one is a new allocation. The slab is
// not pooled — nothing is reused across executions — so a plan reachable from an
// operator, a closure or a reused bind program keeps its slot, and Go's
// collector keeps the whole slab alive through that interior pointer. The one
// cost moved rather than removed: a retained plan pins the slab, at most
// [bindPlanHintMax] plans, which the build's operator tree pins anyway.
//
// # Concurrency
//
// Build-time state of the goroutine that owns b, exactly as pendingBindPlans is:
// [buildOpts.forWorker] clears the slab, so a worker never takes a parent's slot.
// The plans themselves keep their own contract.
func (b *buildOpts) allocBindPlan() *rowBindPlan {
	if b == nil {
		return new(rowBindPlan)
	}
	b.bindPlansMade++
	if len(b.bindPlanSlab) == 0 {
		// The slots this build is still expected to need, this plan included.
		n := b.bindPlanHint - b.bindPlansMade + 1
		if n < 2 {
			return new(rowBindPlan)
		}
		b.bindPlanSlab = make([]rowBindPlan, n)
	}
	p := &b.bindPlanSlab[0]
	b.bindPlanSlab = b.bindPlanSlab[1:]
	return p
}

// newRefsRowBindPlan is the plan of a closure that used to be ungated — every
// node, relationship and path of the row loaded whole for every row — and that
// now loads only the variables its expression can read (rmp #3326). refs is
// [nodeRefsUse]'s answer for the expression: every name the expression can read,
// each marked needsWholeNode. A nil refs — an expression that can read a variable
// it does not spell — yields the ungated plan, exactly as before.
//
// A named variable is loaded exactly as the ungated plan loads it, because
// [populateRowCtx] treats a needsWholeNode use
// as no use at all; the plan differs only by the variables it omits, which the
// expression cannot read. Its contexts are always built on fresh slots (see
// [rowBindPlan.fresh]).
func newRefsRowBindPlan(key any, rs rowSchema, bopts *buildOpts, g *lpg.ReadView[string, float64], refs map[string]*nodeScalarUse) *rowBindPlan {
	p := newKeyedRowBindPlan(key, rs, bopts, g, refs)
	p.fresh = refs != nil
	return p
}

// newWalkLayout returns the [expr.RowLayout] whose slot i is named after walk[i].
// The walk is flattened from a map, so its names are distinct, as the layout
// requires.
func newWalkLayout(walk schemaWalk) *expr.RowLayout {
	names := make([]string, len(walk))
	for i, w := range walk {
		names[i] = w.name
	}
	return expr.NewRowLayout(names)
}

// newProgramLayout is [newWalkLayout] for a bind program: it also marks the
// slots of the scalar columns [populateRowCtx] passes through unchanged, so a
// subquery correlated on such a variable keeps it a scalar inside its body
// ([outerScalars]). vars[i] is the variable of walk[i].
func newProgramLayout(prog *bindProgram) *expr.RowLayout {
	walk := prog.rs.walk
	names := make([]string, len(walk))
	scalar := make([]bool, len(walk))
	for i, w := range walk {
		names[i] = w.name
		scalar[i] = i < len(prog.vars) && prog.vars[i].kind&bindScalarPassThrough != 0
	}
	return expr.NewScalarRowLayout(names, scalar)
}

// flushBindPlans resolves every [rowBindPlan] made since the last flush and
// empties the log. It is called at every scope boundary of the build — see the
// file comment for the list and for why each one must resolve BEFORE it rewrites
// the maps. A nil receiver is a no-op.
func (b *buildOpts) flushBindPlans() {
	if b == nil {
		return
	}
	b.flushing = true
	for p := b.pendingBindPlans; p != nil; {
		next := p.nextPending
		p.nextPending = nil
		p.program()
		p = next
	}
	b.pendingBindPlans = nil
	b.flushing, b.bindSheet = false, nil
}

// scopeFacts is the name-keyed per-variable state of one scope: the three
// scalar-column sets and the four entity-metadata maps [rowBindPlan.resolve] and
// the builders read. It is what [buildOpts.snapshotScopeFacts] captures and
// [buildOpts.restoreScopeFacts] puts back.
type scopeFacts struct {
	scalarCols          map[string]struct{}
	projAliasScalarCols map[string]struct{}
	aggKeyScalarCols    map[string]struct{}
	edgeVarMeta         map[string]edgeVarInfo
	pathVarMeta         map[string]pathVarInfo
	pathVarChain        map[string]pathChainInfo
	vleRelMeta          map[string]vleRelInfo
}

// snapshotScopeFacts copies the facts of the current scope. It is taken before
// the build of a body whose bindings are private to it — a SemiApply,
// AntiSemiApply or RollUpApply inner plan, a FOREACH body, a UNION branch — so
// [buildOpts.restoreScopeFacts] can put the enclosing scope back afterwards, as
// the schema is put back. A nil receiver yields the zero snapshot.
func (b *buildOpts) snapshotScopeFacts() scopeFacts {
	if b == nil {
		return scopeFacts{}
	}
	return scopeFacts{
		scalarCols:          copyMetaMap(b.scalarCols),
		projAliasScalarCols: copyMetaMap(b.projAliasScalarCols),
		aggKeyScalarCols:    copyMetaMap(b.aggKeyScalarCols),
		edgeVarMeta:         copyMetaMap(b.edgeVarMeta),
		pathVarMeta:         copyMetaMap(b.pathVarMeta),
		pathVarChain:        copyMetaMap(b.pathVarChain),
		vleRelMeta:          copyMetaMap(b.vleRelMeta),
	}
}

// restoreScopeFacts resolves the plans the private body made, then puts the facts
// back as s captured them: a body's own bindings are dropped, and a fact of the
// enclosing scope the body shadowed or dropped at one of its own boundaries comes
// back. The maps are restored in place. A nil receiver is a no-op.
func (b *buildOpts) restoreScopeFacts(s scopeFacts) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	b.scalarCols = restoreFactMap(b.scalarCols, s.scalarCols)
	b.projAliasScalarCols = restoreFactMap(b.projAliasScalarCols, s.projAliasScalarCols)
	b.aggKeyScalarCols = restoreFactMap(b.aggKeyScalarCols, s.aggKeyScalarCols)
	b.edgeVarMeta = restoreFactMap(b.edgeVarMeta, s.edgeVarMeta)
	b.pathVarMeta = restoreFactMap(b.pathVarMeta, s.pathVarMeta)
	b.pathVarChain = restoreFactMap(b.pathVarChain, s.pathVarChain)
	b.vleRelMeta = restoreFactMap(b.vleRelMeta, s.vleRelMeta)
}

// restoreFactMap makes dst hold exactly src's entries and returns it. dst is
// rewritten in place when it exists; a nil dst with a non-empty src yields a copy
// of src.
func restoreFactMap[V any](dst, src map[string]V) map[string]V {
	if dst == nil {
		if len(src) == 0 {
			return nil
		}
		dst = make(map[string]V, len(src))
	}
	restoreMetaMap(dst, src)
	return dst
}

// endScope closes the scope a Projection or an EagerAggregation ends: it resolves
// the plans made so far, then drops the facts of every name the boundary does not
// carry into the next scope. keep reports whether a name is carried — an item
// alias of the projection, or a grouping key or aggregate output of the
// aggregation. Dropping is what stops a later clause that introduces a name afresh
// from inheriting the facts of the earlier variable of that name (rmp #2906). A
// nil receiver is a no-op.
//
// The ENTITY facts — the relationship, path and variable-length relationship
// metadata — are dropped for EVERY name, carried or not (rmp #2917 for the
// variable-length relationship list, rmp #2920 and rmp #2878 for the other
// three). Each such fact is a set of column COORDINATES in the layout below the
// boundary: the Expand triplet of a relationship ([edgeVarInfo]), the source
// columns of a fixed-length named path ([pathChainInfo]), the raw hop list of a
// variable-length path or relationship ([pathVarInfo], [vleRelInfo]). A
// Projection or an EagerAggregation re-lays the row, so after it those
// coordinates address other variables. Two things can then happen, and both
// were measured:
//
//   - The boundary CARRIES the variable (`WITH r`, a grouping key `r`). It
//     materialises the value into the variable's own column as a
//     self-describing RelationshipValue, PathValue or list. A kept fact decoded
//     the old coordinates whenever that column did not already hold the value
//     it expected: a NULL relationship carried out of an OPTIONAL MATCH was
//     reconstructed from whatever integer the next layout held at the old edge
//     column, and came back as a fabricated relationship.
//   - The boundary RE-BINDS the name (`WITH 5 AS r`, `WITH [1, 2] AS p`,
//     `WITH count(*) AS r`). The fact then described a different, unrelated
//     variable: `RETURN r` decoded the old triplet and returned null instead of
//     5, `RETURN p` invented a path out of an integer list, and an aggregate
//     aliased to a relationship name was re-evaluated as a scalar function —
//     `count() takes exactly 1 argument(s), got 0`.
//
// With no fact, a later reader reads the variable from its own column, which is
// what both cases require. The scalar-column sets are different: they describe
// the column itself, not coordinates elsewhere, and a boundary registers them
// for the columns it writes, so they are dropped only for the names it does not
// carry.
//
// scalarOut names the boundary's outputs whose column holds a scalar: a computed
// projection item, an aggregate output, a computed grouping key, or a variable
// item that forwards a scalar column under another name. They are registered in
// projAliasScalarCols AFTER the flush, so that no plan made below the boundary
// can read them. Without the registration, a row reader that finds no fact for a
// name upgrades an integer cell to the node whose NodeID it happens to equal.
// NodeIDs derive from node keys that a process-wide counter assigns, so the same
// query over the same data answered `(node#1)` or `1` depending on how many
// nodes the process had created before. The two
// build-time registrations skip exactly the names that shadow an input variable
// (`count(*) AS r` over a bound r, `1 + 1 AS x` over a bound x): a plan below the
// boundary still reads that input variable, and registering the name before the
// flush would have told it the variable was a scalar. A variable item that
// renames a scalar (`WITH y AS x`) was registered nowhere.
func (b *buildOpts) endScope(keep func(string) bool, scalarOut []string) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	dropFacts(b.scalarCols, keep)
	dropFacts(b.projAliasScalarCols, keep)
	dropFacts(b.aggKeyScalarCols, keep)
	clear(b.edgeVarMeta)
	clear(b.pathVarMeta)
	clear(b.pathVarChain)
	clear(b.vleRelMeta)
	for _, name := range scalarOut {
		// A name already in one of the two sets [rowBindPlan.resolve] reads needs
		// no second entry, and skipping it keeps the common aggregate from
		// allocating a map on every execution. aggKeyScalarCols is not one of
		// them, so a computed grouping key is still registered here.
		if _, ok := b.scalarCols[name]; ok {
			continue
		}
		if _, ok := b.projAliasScalarCols[name]; ok {
			continue
		}
		if b.projAliasScalarCols == nil {
			b.projAliasScalarCols = make(map[string]struct{})
		}
		b.projAliasScalarCols[name] = struct{}{}
	}
}

// dropVariable resolves the plans made so far, which read the variable name, then drops
// its facts: the name binds another variable from here on. A nil receiver is a no-op.
func (b *buildOpts) dropVariable(name string) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	delete(b.scalarCols, name)
	delete(b.projAliasScalarCols, name)
	delete(b.aggKeyScalarCols, name)
	delete(b.edgeVarMeta, name)
	delete(b.pathVarMeta, name)
	delete(b.pathVarChain, name)
	delete(b.vleRelMeta, name)
}

// dropFacts deletes from m every name keep does not report.
func dropFacts[V any](m map[string]V, keep func(string) bool) {
	for name := range m {
		if !keep(name) {
			delete(m, name)
		}
	}
}

// resolved returns the resolved walk, resolving it on the first call.
//
// It is the ONLY route to the walk. [populateRowCtx] calls it per row;
// [buildOpts.flushBindPlans] resolves at the scope boundary that follows the
// plan's subtree.
func (p *rowBindPlan) resolved() []boundVar {
	return p.program().vars
}

// rowLayout returns the [expr.RowLayout] of the plan's program.
func (p *rowBindPlan) rowLayout() *expr.RowLayout {
	return p.program().rowLayout()
}

// boundExpr returns e bound to the slots of the plan's layout
// ([bindProgram.boundEntry]), so the contexts this plan builds are read without
// a per-row name lookup (rmp #3348). After the site's first row it costs one
// atomic load and one comparison: the plan keeps a direct reference to the
// bound form ([rowBindPlan.site]), so no row scans the program's entries (rmp
// #3352).
func (p *rowBindPlan) boundExpr(e ast.Expression) ast.Expression {
	if s := p.site.Load(); s != nil && s.src == e {
		return s.dst
	}
	return p.bindSite(e)
}

// bindSite resolves e's bound form and publishes it as the plan's site
// reference when the plan has none. A statement with a fresh-entity reader
// ([buildOpts.fresh]) gets e unchanged: its evaluation rewrites e per
// statement, by a reflective copy that must see the parser's node kinds only.
// An expression the program has no entry left for is evaluated by name, and
// referenced as such.
//
// Safe for concurrent use: the CompareAndSwap publishes one entry, and every
// entry a racing caller builds for e is equivalent.
func (p *rowBindPlan) bindSite(e ast.Expression) ast.Expression {
	if p.bopts != nil && (p.bopts.fresh != nil || p.bopts.boundExprDisabled) {
		return e
	}
	entry := p.program().boundEntry(e)
	if entry == nil {
		entry = &boundExprEntry{src: e, dst: e}
	}
	p.site.CompareAndSwap(nil, entry)
	return entry.dst
}

// program returns the plan's resolved program, resolving it on the first call.
// The common case is one atomic load.
func (p *rowBindPlan) program() *bindProgram {
	if prog := p.prog.Load(); prog != nil {
		return prog
	}
	return p.resolveSlow()
}

// resolveSlow resolves the plan exactly once, under p.mu: from the plan-cache
// entry's program memo when a stored program is the one this resolution would
// produce, otherwise afresh — and a fresh program is offered to the memo for
// later executions. Stored programs are never
// overwritten, and the memo holds at most [layoutMemoMaxEntries] of them.
func (p *rowBindPlan) resolveSlow() *bindProgram {
	p.mu.Lock()
	defer p.mu.Unlock()
	if prog := p.prog.Load(); prog != nil {
		return prog
	}
	var memo *layoutMemo
	if p.key != nil && p.bopts != nil {
		memo = p.bopts.layoutMemo
	}
	if memo != nil {
		if prog := p.stored(memo); prog != nil {
			if memo.counting {
				memo.progHits.Add(1)
			}
			p.prog.Store(prog)
			return prog
		}
		if memo.counting {
			memo.progMisses.Add(1)
		}
	}
	prog := p.resolve()
	if memo != nil {
		prog.use, prog.sheet = p.scalarUse, p.bopts.sheetOf(p.rs.walk)
		memo.storeProgram(p.key, prog)
	}
	p.prog.Store(prog)
	return prog
}

// stored returns the program of memo that p would resolve to now, or nil. The proof is
// [bindProgram.reusableFor], which looks at every variable of the row; it is taken once
// for each [bindSheet] of a flush.
func (p *rowBindPlan) stored(memo *layoutMemo) *bindProgram {
	prog := memo.program(p.key)
	if prog == nil {
		return nil
	}
	b := p.bopts
	if b.flushing && prog.sheet != nil && prog.sheet == b.bindSheet && prog.gated == p.gated &&
		prog.rs.width == p.rs.width && sameWalk(prog.sheet.walk, p.rs.walk) && sameMap(prog.use, p.scalarUse) {
		return prog
	}
	if memo.counting {
		memo.progProofs.Add(1)
	}
	if !prog.reusableFor(p) {
		return nil
	}
	if b.flushing && prog.sheet != nil && sameWalk(prog.sheet.walk, p.rs.walk) {
		b.bindSheet = prog.sheet
	}
	return prog
}

// resolveBoundVar answers, for one variable of the walk, every name-keyed
// question the per-row path used to ask, and returns the entity metadata the
// matching maps carried. It allocates nothing.
func resolveBoundVar(w schemaBinding, b *buildOpts, scalarUse map[string]*nodeScalarUse) (boundVar, bindMeta) {
	v := boundVar{name: w.name, col: w.col}
	var meta bindMeta
	if b != nil {
		// The nil-map guards are kept: a nil map answers every lookup, but
		// the guard is what the original per-row path tested first and it
		// costs nothing here.
		if b.pathVarChain != nil {
			if info, ok := b.pathVarChain[w.name]; ok {
				v.kind |= bindPathChain
				meta.chain = info
			}
		}
		if b.pathVarMeta != nil {
			if info, ok := b.pathVarMeta[w.name]; ok {
				v.kind |= bindPathVLE
				meta.path = info
			}
		}
		if b.vleRelMeta != nil {
			if info, ok := b.vleRelMeta[w.name]; ok {
				v.kind |= bindVLERel
				meta.vleRel = info
			}
		}
		if b.edgeVarMeta != nil {
			if info, ok := b.edgeVarMeta[w.name]; ok {
				v.kind |= bindEdge
				meta.edge = info
			}
		}
		if b.scalarCols != nil {
			if _, ok := b.scalarCols[w.name]; ok {
				v.kind |= bindScalarCol
			}
		}
		if b.projAliasScalarCols != nil {
			if _, ok := b.projAliasScalarCols[w.name]; ok {
				v.kind |= bindProjAliasScalarCol
			}
		}
		if b.bindsNodeOfDelete(w.name) {
			v.kind |= bindNodeOfDelete
		}
		if _, ok := b.scannedNodes()[w.name]; ok {
			v.kind |= bindScannedNode
		}
	}
	if scalarUse != nil {
		if use, ok := scalarUse[w.name]; ok {
			v.kind |= bindScalarUsed
			v.use = use
		}
	}
	return v, meta
}

// resolve builds a fresh program from the plan's inputs and the facts bopts
// holds now. Called at most once per plan, under p.mu.
func (p *rowBindPlan) resolve() *bindProgram {
	walk := p.rs.walk
	vars := make([]boundVar, len(walk))
	for i, w := range walk {
		v, meta := resolveBoundVar(w, p.bopts, p.scalarUse)
		if v.kind&bindEntityKinds != 0 {
			m := meta.owned()
			v.meta = &m
		}
		vars[i] = v
	}
	return &bindProgram{rs: p.rs, vars: vars, gated: p.gated}
}
