package cypher

// pattern_eval.go — runtime implementation of [expr.PatternEvaluator] for
// existential pattern predicates in WHERE clauses (task-961).
//
// # Overview
//
// Pattern predicates such as WHERE (a)-[:T]->(b) are existential checks: they
// evaluate to true iff at least one path matching the pattern exists in the
// graph given the current row bindings. They are NOT graph matches; they
// produce a boolean, not additional rows.
//
// # Algorithm
//
// For each outer row the evaluator:
//
//  1. Collects the start-node anchor from the bound variable in RowContext
//     (or treats the node as unbound, meaning "any node").
//  2. Walks the PathElement linked list hop by hop.
//  3. At each hop it follows edges in the declared direction (outgoing,
//     incoming, or undirected) and filters each relationship by type and by
//     its own property map (if given). A relationship variable already bound
//     on the row restricts a fixed hop to that one relationship.
//  4. For variable-length hops it enumerates relationship-isomorphic paths
//     within the declared min/max depth (see pattern_eval_varlen.go).
//  5. After all hops, checks that the final node satisfies the end-node
//     pattern (labels + properties + bound variable).
//  6. Returns BoolValue(true) on the first complete match found.
//
// # Concurrency
//
// patternEvaluator is NOT safe for concurrent use. Each Engine.Run call
// constructs its own instance. The underlying LPG graph is safe for concurrent
// reads, so concurrent engine calls on the same graph are safe.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	lpg "github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// patternEvaluator implements [expr.PatternEvaluator] using the live LPG
// graph. All edge traversal is performed via the adjacency-list API so no CSR
// snapshot is required.
type patternEvaluator struct {
	g *lpg.ReadView[string, float64]
	// paged is g's paged-engine seam, nil on the old engine; when set, every
	// hop, start-node and end-node read goes through it
	// (pattern_eval_paged.go, task 3456).
	paged exec.PagedSource
	// maxCollectItems bounds the size of the result list a single
	// [ast.PatternComprehension] may build, sharing the buffering-aggregator
	// budget so the cap is consistent and configurable through the same knob
	// (EngineOptions.MaxCollectItems). It is the already-resolved value: a
	// positive number is an active ceiling and zero disables the cap (the
	// explicit opt-out). See [resolvePatternCompBudget].
	maxCollectItems int

	// labelledHop caches the labelled single-hop verdict per pattern occurrence
	// (rmp #2235), so the recogniser runs once per pattern rather than once per
	// outer row. Lazily created: most patterns never reach the recogniser.
	labelledHop map[*ast.PathPattern]*labelledHopShape

	// constNodeProps caches, per node-pattern occurrence, a property map whose
	// every value is a literal or a parameter ([constantPropMap]), so
	// [patternEvaluator.resolveNodeProps] evaluates and allocates it once per
	// query run rather than once per outer row. Lazily created.
	constNodeProps map[*ast.NodePattern]*nodePropValues

	// sameHopRefs caches, per pattern occurrence, which of its property maps
	// read a variable the same element or hop binds ([sameHopRefsOf]; rmp #2916),
	// so the reference walk runs once per query run rather than once per outer
	// row. A nil entry records a pattern with no such map. Lazily created.
	sameHopRefs map[*ast.PathPattern]*sameHopRefs

	// paths caches, per comprehension, the pattern enumerated to build the value of
	// its path variable ([patternEvaluator.pathOf]); nil records one without a path
	// variable. Lazily created.
	paths map[*ast.PatternComprehension]*comprehensionPath

	// params is the enclosing query's fully-resolved parameter map (rmp #2507).
	//
	// [patternEvaluator.checkNodePattern] evaluates an inline property map itself
	// rather than through a planned Filter, and it used to do so with a nil
	// parameter map. That silently broke the ordinary spelling of a pattern
	// predicate: [parser.StripLiterals] hoists a string literal inside a WHERE onto
	// an auto-parameter, so `WHERE (a)-[:KNOWS]->(:Person {name:'B'})` reached this
	// matcher as `{name: $«auto_1»}`, the reference evaluated to NULL, the equality
	// was not truthy, and the predicate rejected every row. A numeric literal is
	// never hoisted, which is why `{age:40}` had always worked and the defect stayed
	// invisible.
	params map[string]expr.Value

	// subEval dispatches an EXISTS { … } / COUNT { … } written inside a pattern
	// comprehension's WHERE or projection (rmp #2507). It was hard-coded nil at
	// both [expr.EvalWith] call sites in [patternEvaluator.EvalPatternComp], so
	// such a subquery answered false / 0 instead of being evaluated.
	subEval expr.SubqueryEvaluator

	// reg is the function registry the node and relationship property maps
	// [patternEvaluator.resolveStep] and [patternEvaluator.resolveNodeProps]
	// evaluate are called with. The build scaffolds set it to the query's registry
	// ([readBuildScaffold.init], [writeEvalScaffold.init]), because a bare pattern
	// predicate reaches [patternEvaluator.EvalPattern] with none: without it
	// `WHERE (a)-[:R {w: toInteger(x)}]->()` failed with "no function registry"
	// (rmp #2913). [patternEvaluator.EvalPatternComp] installs the comprehension's
	// own registry for its duration.
	reg expr.FunctionRegistry

	// fresh is the writing statement's reader of changed entities ([buildOpts.fresh]);
	// nil in a read-only one.
	fresh *freshReader

	// adjacencyCountsDisabled forbids both adjacency-answered rewrites this
	// evaluator can take — the degree count behind `size([ … ])`
	// ([patternEvaluator.CountPatternComp]) and the labelled single hop behind
	// `WHERE (a)-[:K]->(:P)` ([patternEvaluator.matchLabelledHop]) — so each shape
	// enumerates instead. It is set from
	// [EngineOptions.DisableAdjacencyCountRewrites].
	//
	// The polarity is NEGATIVE for the reason [bind] is a setter: the several test
	// call sites of [newPatternEvaluator] pass no Engine, and the zero value must
	// leave them exactly as they were.
	adjacencyCountsDisabled bool

	// relTypeChecks counts [patternEvaluator.edgeMatchesRel] calls. Each call is
	// a versioned pair lookup (HasEdge or EdgeLabels at this view's instant), so
	// the count is the cost unit the bound-end guard in
	// [patternEvaluator.matchOutgoing] and [patternEvaluator.matchIncoming] exists
	// to bound (rmp #2894); the regression test reads it. A plain counter: the
	// evaluator is single-goroutine by contract.
	relTypeChecks uint64

	// Variable-length search state (rmp #2898; see pattern_eval_varlen.go).
	//
	// varLenRowTraversals and varLenTotalTraversals count the relationship slots
	// the exact variable-length search has read in the current top-level
	// evaluation and in the whole query, against the limits MATCH's
	// [exec.VarLengthExpand] applies; evalNesting tells a top-level evaluation,
	// which resets the per-row count and incomingCache, from a nested one.
	// varLenBufs holds one reusable candidate buffer per live search frame, and
	// varLenFrame is the number of live frames.
	varLenRowTraversals   int
	varLenTotalTraversals int
	evalNesting           int
	varLenFrame           int
	varLenBufs            [][]candidateHop

	// hopBuf is the stack of the candidates the live fixed hops still have to
	// try ([patternEvaluator.pagedFixedCandidates], rmp #3535, #3569): one array
	// for the statement instead of one per hop and row. It holds at most the
	// candidates of the hops of one path, and no pointer.
	hopBuf []candidateHop

	// memoVerdicts licenses [patternEvaluator.EvalPattern] to reuse a pattern
	// predicate's verdict across rows of the statement (rmp #3344). It is set
	// only by [readBuildScaffold.evaluators], from [buildOpts.pinnedRead]: a
	// read-only statement at a pinned snapshot observes one state throughout, so
	// a verdict that depends on the start node alone ([memoKeyVar]) is the same
	// on every row carrying that node. A writing statement may observe its own
	// writes between rows and never sets it.
	memoVerdicts bool
	// verdictMemos holds the verdict memo of each pattern occurrence, nil for
	// an occurrence [memoKeyVar] refuses; lastMemoPP / lastMemo cache the most
	// recent entry so a row repeating the occurrence skips the map. Lazily
	// created; bounded by the statement's pattern occurrences, each memo by
	// [patternMemoBits].
	verdictMemos map[*ast.PathPattern]*patternMemo
	lastMemoPP   *ast.PathPattern
	lastMemo     *patternMemo
	// patternMatchRuns counts the pattern predicates EvalPattern actually
	// matched, memo hits excluded (rmp #3344); the regression test reads it. A
	// plain counter, for the same reason as relTypeChecks.
	patternMatchRuns uint64
}

// bind attaches the enclosing query's parameter map and subquery evaluator. It is
// a setter rather than a constructor argument so that the several test call sites
// of [newPatternEvaluator] — which exercise traversal and the element budget, and
// need neither — stay unchanged.
func (pe *patternEvaluator) bind(params map[string]expr.Value, subEval expr.SubqueryEvaluator) {
	pe.params = params
	pe.subEval = subEval
}

// eval evaluates an expression inside a pattern: the WHERE or the projection of a
// comprehension, or a property map.
func (pe *patternEvaluator) eval(ctx context.Context, e ast.Expression, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	if pe.fresh != nil {
		e, row, reg = pe.fresh.prepare(e, row, reg)
	}
	return expr.EvalWith(ctx, e, row, params, reg, pe.subEval, pe)
}

// newPatternEvaluator constructs the evaluator for one query run. The
// maxCollectItems argument carries the Engine's per-query element budget using
// the EngineOptions.MaxCollectItems encoding (0 → DefaultMaxCollectItems, <0 →
// no cap, >0 → that exact budget); it is resolved once here so the hot append
// path compares against a single non-negative ceiling.
func newPatternEvaluator(g *lpg.ReadView[string, float64], maxCollectItems int) *patternEvaluator {
	pe := &patternEvaluator{}
	pe.init(g, maxCollectItems)
	return pe
}

// init sets up an evaluator IN PLACE, so that a caller which already owns
// storage for one — [readBuildScaffold] — can initialise it without a second
// heap allocation. [newPatternEvaluator] is this plus the allocation.
func (pe *patternEvaluator) init(g *lpg.ReadView[string, float64], maxCollectItems int) {
	pe.g = g
	pe.paged = pagedOf(g)
	pe.maxCollectItems = resolvePatternCompBudget(maxCollectItems)
}

// resolvePatternCompBudget maps the EngineOptions.MaxCollectItems encoding to
// the resolved ceiling stored on patternEvaluator, matching the resolution
// buildEagerAggregation applies to the buffering aggregators (#1294):
//
//   - 0  → unset; apply the finite [funcs.DefaultMaxCollectItems]
//   - <0 → the explicit opt-out; 0 disables the cap entirely
//   - >0 → an active budget, used verbatim
func resolvePatternCompBudget(maxCollectItems int) int {
	switch {
	case maxCollectItems < 0:
		return 0 // opt-out: 0 disables the cap
	case maxCollectItems > 0:
		return maxCollectItems
	default:
		return funcs.DefaultMaxCollectItems
	}
}

// EvalPattern implements [expr.PatternEvaluator].
func (pe *patternEvaluator) EvalPattern(ctx context.Context, pp *ast.PathPattern, row expr.RowContext, _ map[string]expr.Value) (expr.Value, error) {
	if pe.g == nil || pp == nil || pp.Head == nil {
		return expr.BoolValue(false), nil
	}
	if err := checkPatternBindings(pp, row); err != nil {
		return nil, err
	}
	// A verdict that depends on the start node alone is computed once per
	// distinct start node on a pinned read-only statement (rmp #3344).
	m, id, keyed := pe.verdictMemoKey(pp, row)
	if keyed {
		if found, hit := m.lookup(id); hit {
			return expr.BoolValue(found), nil
		}
	}
	found, err := pe.evalPatternVerdict(ctx, pp, row)
	if err != nil {
		return nil, err
	}
	if keyed {
		m.store(id, found)
	}
	return expr.BoolValue(found), nil
}

// checkPatternBindings returns an error when a variable of pp is bound in row to
// something other than the node, relationship or list of relationships its place in
// pp asks for (rmp #3843).
func checkPatternBindings(pp *ast.PathPattern, row expr.RowContext) error {
	for el := pp.Head; el != nil; el = el.Next {
		if el.Node != nil && ir.UserNamed(el.Node.Variable) {
			if err := checkPatternBinding(*el.Node.Variable, row, exec.EntityNode); err != nil {
				return err
			}
		}
		if rp := el.Relationship; rp != nil && ir.UserNamed(rp.Variable) {
			want := exec.EntityRelationship
			if rp.Range != nil {
				want = exec.EntityRelationshipList
			}
			if err := checkPatternBinding(*rp.Variable, row, want); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkPatternBinding is [exec.CheckEntity] of the binding of name in row. A slot the
// plan does not classify as a scalar may hold a node by its raw id.
func checkPatternBinding(name string, row expr.RowContext, want exec.EntityKind) error {
	v, ok := row.Get(name)
	if !ok {
		return nil
	}
	if _, isInt := v.(expr.IntegerValue); isInt && want == exec.EntityNode {
		if scalar, known := row.SlotScalar(name); known && !scalar {
			return nil
		}
	}
	return exec.CheckEntity(name, v, want)
}

// evalPatternVerdict matches pp against row: [patternEvaluator.EvalPattern]
// without the verdict memo.
func (pe *patternEvaluator) evalPatternVerdict(ctx context.Context, pp *ast.PathPattern, row expr.RowContext) (bool, error) {
	pe.patternMatchRuns++
	pe.beginEval()
	defer pe.endEval()
	// Labelled single hop (#2235): `WHERE (a)-[:K]->(:P)` asks only whether ONE
	// qualifying neighbour exists, which is one adjacency walk that stops at the
	// first match — not an enumeration of every candidate hop.
	if found, ok := pe.matchLabelledHop(pp, row); ok {
		return found, nil
	}
	return pe.matchPattern(ctx, pp, row)
}

// EvalPatternComp implements the list-producing variant of
// [expr.PatternEvaluator] for [ast.PatternComprehension] expressions.
// It enumerates every match of pc.Pattern given the bindings in row,
// evaluates pc.Predicate (when present) and pc.Projection per match,
// and returns the collected list value. Fixed and variable-length hops, in any
// number and direction, are enumerated under relationship isomorphism.
func (pe *patternEvaluator) EvalPatternComp(ctx context.Context, pc *ast.PatternComprehension, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	if pe.g == nil || pc == nil || pc.Pattern == nil || pc.Pattern.Head == nil {
		return expr.ListValue{}, nil
	}
	if err := checkPatternBindings(pc.Pattern, row); err != nil {
		return nil, err
	}
	pe.beginEval()
	defer pe.endEval()
	prevReg := pe.reg
	pe.reg = reg
	defer func() { pe.reg = prevReg }()
	pp := pc.Pattern
	path := pe.pathOf(pc)
	if path != nil {
		pp = path.pattern
	}
	results := expr.ListValue{}
	appended := 0
	err := pe.enumeratePatternMatches(ctx, pp, row, func(innerRow expr.RowContext) error {
		// Honour cancellation per appended result, not only per start-node /
		// candidate-hop: a comprehension over a supernode anchor enumerates a
		// match per neighbour, so a huge result list must be abortable
		// mid-build. The 4096 stride (firing at appended == 0) matches the
		// ctx-check cadence the exec pipeline breakers use.
		if appended%4096 == 0 {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
		}
		if path != nil {
			pv, perr := pe.pathValue(path, row, innerRow)
			if perr != nil {
				return perr
			}
			innerRow = innerRow.With(path.name, pv)
		}
		if pc.Predicate != nil {
			// pe.subEval, not nil: a comprehension's WHERE may hold an
			// EXISTS { … } / COUNT { … }, which without an evaluator answered
			// false / 0 rather than being evaluated at all (rmp #2507).
			pv, perr := pe.eval(ctx, pc.Predicate, innerRow, params, reg)
			if perr != nil {
				return perr
			}
			if !expr.IsTruthy(pv) {
				return nil
			}
		}
		var projVal = expr.Null
		if pc.Projection != nil {
			v, perr := pe.eval(ctx, pc.Projection, innerRow, params, reg)
			if perr != nil {
				return perr
			}
			projVal = v
		}
		// Bound the result list with the same element budget as collect()
		// (#1294): an anchor with a very high degree would otherwise grow this
		// list without limit, exhausting memory. A zero budget is the explicit opt-out (no cap).
		if pe.maxCollectItems > 0 && appended >= pe.maxCollectItems {
			return funcs.ErrCollectItemsExceeded
		}
		results = append(results, projVal)
		appended++
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// enumeratePatternMatches walks pp and invokes cb once per complete
// match, passing an extended RowContext that binds every named variable
// in pp (node / relationship variables) to its matched value, recursing
// through each successive step. A variable-length hop binds its relationship
// variable to the list of relationships it crossed (rmp #2898).
func (pe *patternEvaluator) enumeratePatternMatches(ctx context.Context, pp *ast.PathPattern, row expr.RowContext, cb func(expr.RowContext) error) error {
	return pe.pagedEnumeratePatternMatches(ctx, pp, row, cb)
}

// enumerateSteps recursively walks the remaining hop list, extending
// the running RowContext with each hop's bindings. When the list is
// empty the callback is invoked with the accumulated row.
//
// used holds the relationships the path has crossed so far (see [relPath]); a
// candidate already on it is skipped, which is openCypher's relationship
// isomorphism (rmp #2895).
//
// late is aligned with steps and marks each hop whose property maps read the
// hop's own relationship or end node ([sameHopRefs]); nil marks none. It is a
// parallel slice rather than a [step] field so that step stays four words: a
// one-hop step slice then fits the stack buffer the compiler gives a small
// non-escaping make in [patternEvaluator.matchPattern].
func (pe *patternEvaluator) enumerateSteps(ctx context.Context, srcID graph.NodeID, steps []step, late []bool, row expr.RowContext, used relPath, cb func(expr.RowContext) error) error {
	if len(steps) == 0 {
		return cb(row)
	}
	s := steps[0]
	isLate := len(late) > 0 && late[0]
	var restLate []bool
	if len(late) > 0 {
		restLate = late[1:]
	}
	// A late hop's maps read the hop's own variables, so they are resolved per
	// candidate, once those are bound ([patternEvaluator.lateHopQualifies]); until
	// then s carries none and the candidates are filtered by type and label only.
	if s.hasProps() && !isLate {
		var ok bool
		var err error
		if s, ok, err = pe.resolveStep(ctx, s, row); err != nil || !ok {
			return err
		}
	}
	remaining := steps[1:]
	if s.isVarLen() {
		return pe.enumerateVarLen(ctx, srcID, s, isLate, remaining, restLate, row, used, cb)
	}
	if s.hasRelVar() {
		if c, bound, found := pe.boundRelHop(srcID, s, row); bound {
			inst := c.instance()
			dstID := c.traversalDst()
			if !found || relUsed(used, inst) || !pe.checkEndNode(s, dstID, row) {
				return nil
			}
			next := cloneRow(row)
			if s.node != nil && s.node.Variable != nil {
				next.Set(*s.node.Variable, pe.varLenNodeValue(dstID))
			}
			if isLate {
				if ok, err := pe.lateHopQualifies(ctx, s, c, dstID, next); err != nil || !ok {
					return err
				}
			}
			return pe.enumerateSteps(ctx, dstID, remaining, restLate, next, pushRel(used, inst), cb)
		}
	}

	dir := ast.RelDirectionOutgoing
	if s.rel != nil {
		dir = s.rel.Direction
	}
	// One traversal cursor in the hop's direction: an undirected hop reads a
	// self-loop once, an incoming hop includes the node's self-loops — the
	// multiplicities the two collectors below produce.
	defer pe.releaseHops(len(pe.hopBuf))
	cands, err := pe.pagedFixedCandidates(ctx, srcID, s, dir, false, 0)
	if err != nil {
		return err
	}
	return pe.enumerateCandidates(ctx, s, isLate, cands, remaining, restLate, row, used, cb)
}

// enumerateCandidates extends the match through every candidate of the fixed
// hop s — its relationships, already filtered by type and, unless the hop is
// late, by its property map — binding the hop's variables and recursing into
// the remaining steps from the node each candidate reaches. It serves both
// engines: the node and relationship values are materialised by
// [patternEvaluator.varLenNodeValue] and [patternEvaluator.varLenRelValue].
func (pe *patternEvaluator) enumerateCandidates(ctx context.Context, s step, isLate bool, candidates []candidateHop, remaining []step, restLate []bool, row expr.RowContext, used relPath, cb func(expr.RowContext) error) error {
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		inst := c.instance()
		if relUsed(used, inst) {
			continue
		}
		// Advance to the TRAVERSAL destination, not to the hop's stored dstID.
		// The two coincide on a forward leg but are opposite on the reverse leg
		// of an incoming / undirected hop, where the anchor is the stored dstID
		// and the neighbour we are walking to is the stored srcID (rmp #2505).
		dstID := c.traversalDst()
		if !pe.checkEndNode(s, dstID, row) {
			continue
		}
		next := cloneRow(row)
		if s.node != nil && s.node.Variable != nil {
			next.Set(*s.node.Variable, pe.varLenNodeValue(dstID))
		}
		if s.rel != nil && s.rel.Variable != nil {
			next.Set(*s.rel.Variable, pe.varLenRelValue(c))
		}
		if isLate {
			ok, err := pe.lateHopQualifies(ctx, s, c, dstID, next)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		if err := pe.enumerateSteps(ctx, dstID, remaining, restLate, next, pushRel(used, inst), cb); err != nil {
			return err
		}
	}
	return nil
}

// lateHopQualifies evaluates the property maps of the late hop s against next —
// the row with the hop's relationship and end node bound — and reports whether
// the relationship c crosses and its end node dstID satisfy them (rmp #2916). s
// is unresolved: the caller has applied the type, label and bound-variable
// filters only.
func (pe *patternEvaluator) lateHopQualifies(ctx context.Context, s step, c candidateHop, dstID graph.NodeID, next expr.RowContext) (bool, error) {
	rs, ok, err := pe.resolveStep(ctx, s, next)
	if err != nil || !ok {
		return false, err
	}
	if ok, err := pe.varLenPropsMatch(ctx, c, rs.props); err != nil || !ok {
		return false, err
	}
	return rs.nodeProps == nil || pe.checkNodePattern(rs.node, rs.nodeProps, dstID), nil
}

// candidateHop describes one (rel, dst) traversal candidate found by
// enumerateSteps. handle is the stable per-edge handle stamped on the specific
// adjacency slot this candidate came from (0 when the graph carries no handles,
// e.g. pre-handle storage). It lets [relValueFromHop] report
// the type of THIS parallel instance rather than the whole pair's deterministic
// pick, so an untyped `[r]` over a multi-type parallel pair enumerates each
// instance's own type(r) (rmp #2017).
//
// # Orientation contract
//
// srcID and dstID are ALWAYS recorded in STORAGE order — the
// edge's CREATE direction — never in traversal order, and forward says which
// way the traversal crossed it. Storage order is what the by-handle type and
// property stores are keyed by, and what startNode/endNode must report (the
// #2504 contract), so recording it here lets [relValueFromHop] read all three
// off the hop with no orientation guesswork. The price is that consumers which
// need the node the traversal ADVANCES to must ask for it: use
// [candidateHop.traversalDst], never dstID (rmp #2505).
//
// slot is the position of this relationship in srcID's adjacency entry, so
// (srcID, slot) is its identity in the view — see [relInstance].
type candidateHop struct {
	srcID, dstID graph.NodeID
	handle       uint64
	slot         int
	forward      bool
}

// instance returns the identity of the relationship this hop crosses.
func (c candidateHop) instance() relInstance { return relInstance{src: c.srcID, slot: c.slot} }

// traversalDst returns the node this hop advances the traversal to. Because the
// hop records STORAGE order, that is dstID on a forward leg and srcID on the
// reverse leg of an incoming / undirected hop — where dstID is the anchor the
// traversal came FROM. Reading dstID directly on a reverse leg re-binds the
// anchor and leaves the walk standing still, which is precisely the defect
// rmp #2505 fixed.
func (c candidateHop) traversalDst() graph.NodeID {
	if c.forward {
		return c.dstID
	}
	return c.srcID
}

// relInstance identifies one relationship of the view: its storage-order source
// and the relationship's position in that source's adjacency entry. In a directed
// adjacency every relationship occupies exactly one slot of exactly one entry,
// and one evaluation reads every entry at one instant, so two slots are the same
// relationship exactly when their instances are equal. The identity needs no
// handle, so it holds equally on storage that stamps none.
type relInstance struct {
	src  graph.NodeID
	slot int
}

// relPath is the stack of relationships a partial match has crossed, used to
// enforce openCypher's relationship isomorphism: one relationship may fill at
// most one relationship slot of a pattern (the TCK rejects a re-used
// relationship variable with RelationshipUniquenessViolation, Match3 [29], and
// relies on the rule inside a pattern predicate, Pattern1 [10] and [18]) — rmp
// #2895.
//
// A pattern of one fixed hop cannot re-use a relationship, so [newRelPath]
// returns nil for it and the single-hop paths keep their pair-based shortcuts
// untouched. Any longer pattern gets a path pre-sized to its fixed hops plus a
// margin per variable-length hop. A variable-length hop records every
// relationship it crosses — taking a path from [ensureRelPath] when it is the
// whole pattern — so uniqueness holds between it and every other hop of the
// pattern (rmp #2898).
type relPath = []relInstance

// newRelPath returns the path to thread through a match of steps: nil when the
// pattern is a single hop (or none), else an empty path with room for every fixed
// hop and relPathVarLenReserve relationships per variable-length hop. A pattern
// that is one variable-length hop gets its path from [ensureRelPath] only when it
// needs the exact search, so the reachability fast path allocates none.
func newRelPath(steps []step) relPath {
	if len(steps) < 2 {
		return nil
	}
	n := len(steps)
	for _, s := range steps {
		if s.isVarLen() {
			n += relPathVarLenReserve
		}
	}
	return make(relPath, 0, n)
}

// ensureRelPath returns used, or a fresh tracked path when used tracks nothing:
// a variable-length hop must record the relationships it crosses even when it is
// the whole pattern.
func ensureRelPath(used relPath) relPath {
	if cap(used) == 0 {
		return make(relPath, 0, relPathVarLenReserve)
	}
	return used
}

// relPathVarLenReserve is the capacity [newRelPath] reserves per variable-length
// hop, so that paths up to this length never grow the backing array. A longer path
// grows it by append, which stays sound: each extension is consumed by its
// recursion before a sibling can overwrite it.
const relPathVarLenReserve = 8

// relUsed reports whether r is already on used. Paths are a handful of hops, so
// a linear scan beats any set.
func relUsed(used relPath, r relInstance) bool {
	for _, u := range used {
		if u == r {
			return true
		}
	}
	return false
}

// pushRel returns used with r appended, or used unchanged when uniqueness is not
// tracked (a nil path). A path sibling hops extend at the same depth shares one
// backing array, which is sound because each extension is consumed by its
// recursion before the next sibling overwrites it.
func pushRel(used relPath, r relInstance) relPath {
	if cap(used) == 0 {
		return used
	}
	return append(used, r)
}

// cloneRow returns a shallow copy of row so the callback never mutates
// the caller's bindings. The copy owns its slots and overflow map, so the names
// the walk binds on it — none of which the plan layout need hold — never reach
// row (rmp #2876).
func cloneRow(row expr.RowContext) expr.RowContext {
	return row.Clone()
}

// matchPattern returns true iff at least one path in the graph matches pp
// given the bindings in row.
func (pe *patternEvaluator) matchPattern(ctx context.Context, pp *ast.PathPattern, row expr.RowContext) (bool, error) {
	return pe.pagedMatchPattern(ctx, pp, row)
}

// step bundles a single (relationship, destination-node) hop.
//
// props is the hop's relationship property map evaluated against the row the
// hop is matched under ([patternEvaluator.resolveStep]); it is nil when the
// pattern declares none. A non-nil props makes every verdict of the hop a
// per-SLOT one, because parallel relationships between one pair may carry
// different properties (rmp #2908).
//
// nodeProps holds the values of the destination node's property map, aligned
// with its map-literal keys and evaluated against the same row
// ([patternEvaluator.resolveNodeProps]; rmp #2913); it is nil when the node
// pattern declares none.
type step struct {
	rel       *ast.RelationshipPattern
	node      *ast.NodePattern
	props     expr.MapValue
	nodeProps *nodePropValues
}

// hasProps reports whether the hop declares a relationship or a destination-node
// property map. It is the inlinable guard in front of
// [patternEvaluator.resolveStep].
func (s step) hasProps() bool {
	return (s.rel != nil && s.rel.Properties != nil) || (s.node != nil && s.node.Properties != nil)
}

// hasRelVar reports whether the hop names its relationship at all. It is the
// inlinable guard in front of [patternEvaluator.boundRelHop].
func (s step) hasRelVar() bool { return s.rel != nil && s.rel.Variable != nil }

// collectSteps builds the ordered slice of (rel, node) steps from the
// PathElement linked list, starting at el.Next (skipping the head node which
// is handled separately).
func collectSteps(head *ast.PathElement) []step {
	// Pre-sized: one allocation whatever the step size, rather than append's
	// growth sequence.
	n := 0
	for el := head.Next; el != nil; el = el.Next {
		if el.Relationship != nil {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	steps := make([]step, 0, n)
	el := head.Next
	for el != nil {
		if el.Relationship != nil {
			steps = append(steps, step{rel: el.Relationship, node: el.Node})
		}
		el = el.Next
	}
	return steps
}

// matchSteps recursively evaluates each hop in the step list starting from
// srcID, returning true when all hops produce at least one complete path.
//
// used is the [relPath] of the match so far: nil for a one-hop pattern, which
// cannot re-use a relationship, and otherwise the relationships already crossed,
// none of which a later hop may cross again (rmp #2895).
func (pe *patternEvaluator) matchSteps(ctx context.Context, srcID graph.NodeID, steps []step, row expr.RowContext, used relPath) (bool, error) {
	if len(steps) == 0 {
		return true, nil
	}
	s := steps[0]
	remaining := steps[1:]

	if s.isVarLen() {
		return pe.matchVarLen(ctx, srcID, s, remaining, row, used)
	}
	return pe.matchSingleHop(ctx, srcID, s, remaining, row, used)
}

// matchSingleHop follows a single fixed-length hop and recurses.
//
// direction × filter × recursion branches; extracted helpers bring each below 15
func (pe *patternEvaluator) matchSingleHop(ctx context.Context, srcID graph.NodeID, s step, remaining []step, row expr.RowContext, used relPath) (bool, error) {
	if !s.hasRelVar() {
		return pe.matchUnboundHop(ctx, srcID, s, remaining, row, used)
	}
	if c, bound, found := pe.boundRelHop(srcID, s, row); bound {
		inst := c.instance()
		if !found || relUsed(used, inst) || !pe.checkEndNode(s, c.traversalDst(), row) {
			return false, nil
		}
		return pe.matchSteps(ctx, c.traversalDst(), remaining, row, pushRel(used, inst))
	}
	return pe.matchUnboundHop(ctx, srcID, s, remaining, row, used)
}

// matchUnboundHop is [patternEvaluator.matchSingleHop] for a hop whose
// relationship variable, if any, is not bound on the row.
func (pe *patternEvaluator) matchUnboundHop(ctx context.Context, srcID graph.NodeID, s step, remaining []step, row expr.RowContext, used relPath) (bool, error) {
	return pe.pagedMatchHop(ctx, srcID, s, remaining, row, used)
}

// boundEndID resolves the bound variable of a hop's end-node pattern ONCE per
// hop evaluation, so the per-neighbour loops can reject a non-matching
// neighbour with one integer comparison instead of a versioned edge-label
// lookup (rmp #2894).
//
// bound reports whether np names a variable present in row; when it does, ok
// reports whether that value denotes a node. bound && !ok means no neighbour can
// satisfy the end node — exactly the verdict [patternEvaluator.checkEndNode]
// returns for every candidate in that case.
func (pe *patternEvaluator) boundEndID(np *ast.NodePattern, row expr.RowContext) (id graph.NodeID, bound, ok bool) {
	if np == nil || np.Variable == nil {
		return 0, false, false
	}
	v, present := row.Get(*np.Variable)
	if !present {
		return 0, false, false
	}
	id, ok = pe.valueNodeID(v)
	return id, true, ok
}

// endNodePatternOK is [patternEvaluator.checkEndNode] minus the bound-variable
// comparison, for callers that have already applied it through
// [patternEvaluator.boundEndID].
func (pe *patternEvaluator) endNodePatternOK(s step, dstID graph.NodeID) bool {
	return s.node == nil || pe.checkNodePattern(s.node, s.nodeProps, dstID)
}

// resolveStep evaluates the relationship property map of s against row, the row
// the hop is matched under, and returns s carrying it (rmp #2908). ok is false
// when the map cannot be satisfied by any relationship: a map expression that
// does not evaluate to a map (a NULL parameter included). An empty map
// constrains nothing, so s is returned unchanged for it as for no map at all.
//
// Each value is evaluated once per hop evaluation, not once per candidate slot,
// so the per-slot test in [patternEvaluator.slotPropsMatch] is a plain
// comparison. A NULL value is kept: it equals nothing, so the hop matches no
// relationship, which is what MATCH answers for `[:R {w: null}]`.
func (pe *patternEvaluator) resolveStep(ctx context.Context, s step, row expr.RowContext) (step, bool, error) {
	nodeProps, ok, err := pe.resolveNodeProps(ctx, s.node, row)
	if err != nil || !ok {
		return s, false, err
	}
	s.nodeProps = nodeProps
	if s.rel == nil || s.rel.Properties == nil {
		return s, true, nil
	}
	if ml, isLit := s.rel.Properties.(*ast.MapLiteral); isLit {
		if len(ml.Keys) == 0 {
			return s, true, nil
		}
		props := make(expr.MapValue, len(ml.Keys))
		for i, k := range ml.Keys {
			v, err := pe.eval(ctx, ml.Values[i], row, pe.params, pe.reg)
			if err != nil {
				return s, false, err
			}
			props[k] = v
		}
		s.props = props
		return s, true, nil
	}
	v, err := pe.eval(ctx, s.rel.Properties, row, pe.params, pe.reg)
	if err != nil {
		return s, false, err
	}
	m, isMap := v.(expr.MapValue)
	if !isMap {
		return s, false, nil
	}
	if len(m) > 0 {
		s.props = m
	}
	return s, true, nil
}

// boundRelHop resolves a fixed hop whose relationship variable is already bound
// on row (rmp #2905). A bound variable denotes ONE relationship, so the hop may
// cross that relationship and no other: `WITH r … WHERE (a)-[r]->(b)` holds only
// when r itself runs from a to b, exactly as `MATCH (a)-[r]->(b)` with r bound.
//
// bound reports whether the variable is bound; when it is, found reports whether
// the relationship can fill this hop from cur, and c is it. It can when the value
// is a relationship, the hop's direction allows crossing it from cur (outgoing:
// cur is its start; incoming: its end; undirected: either, a self-loop once), it
// is still stored in the view, and its type and properties satisfy the hop. Any
// other value — NULL, or a value that is not a relationship — fills no hop.
//
// The relationship is located by its identity — the stable handle and the stored
// endpoints the value carries, the triple [patternEvaluator.walkBoundRelList]
// matches on — in its start node's adjacency entry, so the slot, and with it the
// [relInstance] relationship isomorphism tracks, is the one every other hop of
// the pattern sees. The lookup reads one entry, where the unbound incoming hop
// scans the graph.
func (pe *patternEvaluator) boundRelHop(cur graph.NodeID, s step, row expr.RowContext) (c candidateHop, bound, found bool) {
	// A synthetic name was minted for an anonymous relationship, which binds
	// nothing; skipping it also spares the row lookup on every anonymous hop.
	if s.rel == nil || !ir.UserNamed(s.rel.Variable) {
		return c, false, false
	}
	v, present := row.Get(*s.rel.Variable)
	if !present {
		return c, false, false
	}
	id, start, end, isRel := relIdentity(v)
	if !isRel {
		return c, true, false
	}
	dir := hopDirection(s.rel)
	switch {
	case start == cur && dir != ast.RelDirectionIncoming:
		c.forward = true
	case end == cur && dir != ast.RelDirectionOutgoing:
		c.forward = false
	default:
		return c, true, false
	}
	c, found = pe.pagedBoundRel(c, id, start, end, s)
	return c, true, found
}

// relIdentity extracts the identity of a relationship value — its stable handle
// and its stored start and end nodes. ok is false for every other value, NULL
// included.
//
// A [*expr.LazyRelationshipValue] never reaches here, so it has no case (rmp
// #2674). The lazy form is built only for a variable whose every use in the
// evaluated expression is a scalar property access or a type predicate, and the
// use analysis ([analysePatternPredicateUse]) marks every relationship variable a
// pattern names as a whole-entity use, which loads it in the eager form — a
// pattern is the only route into this function.
func relIdentity(v expr.Value) (id uint64, start, end graph.NodeID, ok bool) {
	if r, isRel := v.(expr.RelationshipValue); isRel {
		return r.ID, graph.NodeID(r.StartID), graph.NodeID(r.EndID), true
	}
	return 0, 0, 0, false
}

// checkStartNode validates that the start node (at srcID) satisfies the
// optional labels/properties in np and is consistent with any bound variable.
//
// props holds np's property-map values as [patternEvaluator.resolveNodeProps]
// evaluated them.
func (pe *patternEvaluator) checkStartNode(np *ast.NodePattern, props *nodePropValues, srcID graph.NodeID, row expr.RowContext) bool {
	if np == nil {
		return true
	}
	// If variable is bound, it must equal srcID.
	if np.Variable != nil {
		varName := *np.Variable
		if v, ok := row.Get(varName); ok {
			boundID, resolved := pe.valueNodeID(v)
			if !resolved || boundID != srcID {
				return false
			}
		}
	}
	return pe.checkNodePattern(np, props, srcID)
}

// checkEndNode validates that the candidate destination node satisfies the
// optional labels/properties of the hop's node pattern and any bound variable
// constraint. s must have passed through [patternEvaluator.resolveStep] when it
// declares a property map.
func (pe *patternEvaluator) checkEndNode(s step, dstID graph.NodeID, row expr.RowContext) bool {
	np := s.node
	if np == nil {
		return true
	}
	if np.Variable != nil {
		varName := *np.Variable
		if v, ok := row.Get(varName); ok {
			boundID, resolved := pe.valueNodeID(v)
			if !resolved || boundID != dstID {
				return false
			}
		}
	}
	return pe.checkNodePattern(np, s.nodeProps, dstID)
}

// resolveNodeProps evaluates the property map of np against row, the row the
// node is matched under, with the query's parameters, function registry and
// subquery evaluator — as MATCH's planned Filter does. ok is false when the map
// can match no node: a value that raises no error but compares as NULL is kept,
// because it equals nothing and [patternEvaluator.checkNodePattern] then rejects
// every node, which is what MATCH answers for `(:N {k: null})`.
//
// It used to be evaluated inside checkNodePattern against an EMPTY row and no
// registry, so a value that read an outer variable — `WHERE (a)-->(:N {k:
// x.k})` — was NULL and matched nothing, and a function call failed and was
// swallowed as a non-match (rmp #2913).
//
// A map that is not a literal (a parameter) constrains nothing, as before, and
// an empty literal constrains nothing either; both yield nil. The values are
// returned in the order of the map literal's keys.
func (pe *patternEvaluator) resolveNodeProps(ctx context.Context, np *ast.NodePattern, row expr.RowContext) (*nodePropValues, bool, error) {
	if np == nil || np.Properties == nil {
		return nil, true, nil
	}
	ml, isLit := np.Properties.(*ast.MapLiteral)
	if !isLit || len(ml.Keys) == 0 {
		return nil, true, nil
	}
	constant := constantPropMap(ml)
	if constant {
		if props, ok := pe.constNodeProps[np]; ok {
			return props, true, nil
		}
	}
	props := &nodePropValues{keys: ml.Keys, vals: make([]expr.Value, len(ml.Values))}
	for i, e := range ml.Values {
		// pe.params (rmp #2507): StripLiterals hoists a string literal inside a
		// WHERE onto an auto-parameter, and a pattern predicate is a WHERE.
		v, err := pe.eval(ctx, e, row, pe.params, pe.reg)
		if err != nil {
			return nil, false, err
		}
		props.vals[i] = v
	}
	if constant {
		if pe.constNodeProps == nil {
			pe.constNodeProps = make(map[*ast.NodePattern]*nodePropValues, 1)
		}
		pe.constNodeProps[np] = props
	}
	return props, true, nil
}

// nodePropValues holds the values of a node pattern's property map, aligned with
// the keys of its map literal. It is held by pointer so that [step], which is
// copied at every hop of the recursive match, stays four words.
type nodePropValues struct {
	keys []string // the map literal's keys; shared, never written
	vals []expr.Value
}

// constantPropMap reports whether every value of ml is a literal scalar or a
// parameter, so the map evaluates to the same value on every row of a query run.
func constantPropMap(ml *ast.MapLiteral) bool {
	for _, v := range ml.Values {
		switch v.(type) {
		case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral,
			*ast.NullLiteral, *ast.Parameter:
		default:
			return false
		}
	}
	return true
}

// sameHopRefs records which property maps of one pattern read a variable that
// the same element or hop binds (rmp #2916).
//
// openCypher evaluates an element's property map as the equivalent predicate on
// the element (clauses/match/Match2.feature [5], Match1.feature [4]), and MATCH —
// the parity oracle, the TCK being silent on references inside one pattern —
// evaluates it once the element and its hop are bound: a relationship map and
// its end node's map both see the hop's relationship, its end node, and every
// element before them, and a start node's map sees the start node. A variable
// bound only by a LATER hop reads as NULL there. The enumerating evaluator
// resolved every map before the hop's candidate was chosen, so a map reading the
// hop's own relationship or end node read NULL and matched nothing.
//
// start marks the start node's map reading the start node; hops[i] marks the
// i-th hop (in [collectSteps] order) whose relationship or end-node map reads
// the hop's relationship variable or end-node variable. References to earlier
// elements need no mark: [patternEvaluator.enumerateSteps] resolves a hop
// against the row that already binds them. Only the enumerating route consults
// it: a bare pattern predicate may not introduce a variable
// (expressions/pattern/Pattern1.feature [10]), so every variable the maps of
// [patternEvaluator.matchPattern] read is already on the outer row.
type sameHopRefs struct {
	start bool
	hops  []bool
}

// sameHopRefsOf returns the [sameHopRefs] of pp, or nil when no map of pp reads a
// variable its own element or hop binds, computing it once per query run.
func (pe *patternEvaluator) sameHopRefsOf(pp *ast.PathPattern) *sameHopRefs {
	if refs, ok := pe.sameHopRefs[pp]; ok {
		return refs
	}
	refs := computeSameHopRefs(pp)
	if pe.sameHopRefs == nil {
		pe.sameHopRefs = make(map[*ast.PathPattern]*sameHopRefs, 1)
	}
	pe.sameHopRefs[pp] = refs
	return refs
}

// computeSameHopRefs is [patternEvaluator.sameHopRefsOf] without the cache.
func computeSameHopRefs(pp *ast.PathPattern) *sameHopRefs {
	var refs sameHopRefs
	found := false
	if np := pp.Head.Node; np != nil && np.Properties != nil && np.Variable != nil {
		refs.start = exprMayRead(np.Properties, *np.Variable, "")
		found = refs.start
	}
	for el := pp.Head.Next; el != nil; el = el.Next {
		rel := el.Relationship
		if rel == nil {
			continue
		}
		var relVar, nodeVar string
		if rel.Variable != nil {
			relVar = *rel.Variable
		}
		np := el.Node
		if np != nil && np.Variable != nil {
			nodeVar = *np.Variable
		}
		late := (rel.Properties != nil && exprMayRead(rel.Properties, relVar, nodeVar)) ||
			(np != nil && np.Properties != nil && exprMayRead(np.Properties, relVar, nodeVar))
		refs.hops = append(refs.hops, late)
		found = found || late
	}
	if !found {
		return nil
	}
	return &refs
}

// exprMayRead reports whether e may read the variable a or b; an empty name
// matches nothing. It fails closed: an expression kind it does not walk — a
// nested pattern, a subquery, or a kind added later — counts as a read, which
// costs a per-candidate evaluation but never a wrong answer. A name shadowed by
// a comprehension or reduce variable also counts, for the same reason.
func exprMayRead(e ast.Expression, a, b string) bool {
	switch n := e.(type) {
	case nil:
		return false
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral,
		*ast.OverflowIntLit, *ast.NullLiteral, *ast.StarLiteral, *ast.Parameter:
		return false
	case *ast.Variable:
		return n != nil && n.Name != "" && (n.Name == a || n.Name == b)
	case *ast.Property:
		return exprMayRead(n.Receiver, a, b)
	case *ast.LabelPredicate:
		return exprMayRead(n.Receiver, a, b)
	case *ast.UnaryOp:
		return exprMayRead(n.Operand, a, b)
	case *ast.BinaryOp:
		return exprMayRead(n.Left, a, b) || exprMayRead(n.Right, a, b)
	case *ast.FunctionInvocation:
		return anyMayRead(n.Args, a, b)
	case *ast.ListLiteral:
		return anyMayRead(n.Elements, a, b)
	case *ast.MapLiteral:
		return anyMayRead(n.Values, a, b)
	case *ast.SubscriptExpr:
		return exprMayRead(n.Expr, a, b) || exprMayRead(n.Index, a, b)
	case *ast.SliceExpr:
		return exprMayRead(n.Expr, a, b) || exprMayRead(n.From, a, b) || exprMayRead(n.To, a, b)
	case *ast.CaseExpression:
		if exprMayRead(n.Subject, a, b) || exprMayRead(n.ElseExpr, a, b) {
			return true
		}
		for _, alt := range n.Alternatives {
			if exprMayRead(alt.Condition, a, b) || exprMayRead(alt.Consequent, a, b) {
				return true
			}
		}
		return false
	case *ast.ListComprehension:
		return exprMayRead(n.Source, a, b) || exprMayRead(n.Predicate, a, b) || exprMayRead(n.Projection, a, b)
	case *ast.ReduceExpr:
		return exprMayRead(n.Init, a, b) || exprMayRead(n.Source, a, b) || exprMayRead(n.Projection, a, b)
	case *ast.MapProjection:
		if exprMayRead(n.Subject, a, b) {
			return true
		}
		for _, it := range n.Items {
			if exprMayRead(it.Value, a, b) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// anyMayRead is [exprMayRead] over a list of expressions.
func anyMayRead(es []ast.Expression, a, b string) bool {
	for _, e := range es {
		if exprMayRead(e, a, b) {
			return true
		}
	}
	return false
}

// checkNodePattern validates that nodeID satisfies the label constraints
// declared in np and its property map, whose values props holds as
// [patternEvaluator.resolveNodeProps] evaluated them.
func (pe *patternEvaluator) checkNodePattern(np *ast.NodePattern, props *nodePropValues, nodeID graph.NodeID) bool {
	if len(np.Labels) == 0 && props == nil {
		return true
	}
	return pe.pagedNodePatternOK(np, props, nodeID)
}

// nodePatternFilter returns false when np has labels/properties that the
// given row does not satisfy. Used for single-node (no-hop) patterns.
func (pe *patternEvaluator) nodePatternFilter(_ *ast.NodePattern, _ expr.RowContext) bool {
	return true // single-node patterns with no hops are always considered matched if the node exists
}
