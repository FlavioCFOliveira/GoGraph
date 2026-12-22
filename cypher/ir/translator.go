package ir

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// FromAST converts a post-parse [ast.Query] into a [LogicalPlan] tree following
// the Marton (2017) algebra. The function dispatches per clause and assembles
// operators bottom-up.
//
// Unsupported constructs (FOREACH, multi-graph constructs beyond UNION) return a
// [*TranslateError] so callers can distinguish them from internal failures.
//
// Concurrency: FromAST MUTATES q. It names q's anonymous pattern entities in
// place — both here, up front, for every subquery body (see
// [NameSubqueryAnonymousEntities]) and during the translation walk itself, at the
// [translator.freshAnonVar] sites in match.go and writes.go. It is therefore safe
// to call concurrently only on DISTINCT ASTs, and must never run concurrently
// with any other access to q. The plan-cache builder satisfies this by parsing a
// private AST per cache miss and publishing it only after FromAST returns; the
// godoc here previously claimed statelessness, which was never true (rmp #2508).
//
// It is [FromASTContext] under a context that is never done.
func FromAST(q ast.Query) (LogicalPlan, error) {
	return FromASTContext(context.Background(), q)
}

// FromASTContext is [FromAST] stopped by ctx: once ctx is done the translation
// returns ctx.Err() and no plan. A statement of the maximum length holds tens of
// thousands of clauses, and the caller's deadline covers planning it (rmp #3800).
//
// The translation checks ctx at every clause, path hop and projection item. A
// cancelled translation can leave q with part of its anonymous entities named, so q
// must not be used again.
func FromASTContext(ctx context.Context, q ast.Query) (LogicalPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Name every anonymous entity inside every subquery body BEFORE the
	// translation walk, so that the per-execution re-translation of those bodies
	// (ir.TranslateSubquery, driven once per Run by the subquery evaluator) finds
	// them all non-nil and writes nothing into the by-then-shared AST. This is
	// the fix for the rmp #2508 data race; see NameSubqueryAnonymousEntities for
	// why it belongs here and not at the point of use.
	NameSubqueryAnonymousEntities(q)
	t := &translator{ctx: ctx}
	t.moveLateCompProps(q)
	return t.query(q)
}

// stopped returns the context's error once it is done. It reads the context on one
// call in 64.
func (t *translator) stopped() error {
	t.checks++
	if t.ctx == nil || t.checks&63 != 0 {
		return nil
	}
	return t.ctx.Err()
}

// TranslateSubquery translates a single-query AST (the body of an EXISTS / COUNT
// subquery) into a [LogicalPlan] rooted at an [Argument] leaf carrying the
// supplied correlation variables and ArgTag. The returned plan is suitable as
// the inner pipeline of a per-row subquery driver.
//
// The body's reading clauses AND its trailing RETURN are both translated, so the
// plan's row count is the body's own output cardinality — after any DISTINCT,
// ORDER BY, SKIP, LIMIT or aggregation the RETURN carries. That is the quantity
// COUNT { … } counts and the one EXISTS { … } tests for emptiness; see the
// citation at the q.Return branch below. A body with no trailing RETURN takes
// exactly the path it always did.
//
// outerVars is the list of variable names visible from the lexical outer
// scope at the subquery's call site; they are injected into the inner
// pipeline through the leading Argument so correlated patterns (e.g.
// (n)-->() where n is bound outside) observe the outer row's bindings at
// runtime.
//
// argTag must equal the tag the physical builder will register the seed
// [Argument] under in its argByTag map; the leading IR Argument carries this
// tag so the leaf operator resolves to the same exec.Argument instance.
//
// Concurrency: safe to call concurrently on the SAME q, but only because q's
// anonymous pattern entities were already named by
// [NameSubqueryAnonymousEntities] while the AST was still private, so every
// nil-guarded write below is unreachable. That precondition is what makes the
// call safe — it is not stateless, and it was not safe before rmp #2508. The
// regression test TestSubqueryConcurrentFirstExecution_2508 is what holds the
// precondition in place.
//
// # A UNION body (rmp #2627)
//
// When q is a *ast.MultiQuery the result is the left-associative fold of the
// branches under [Union] (UNION) or [UnionAll] (UNION ALL) — the same shape
// [translator.multiQuery] gives a top-level UNION — and every branch is a
// [ProduceResults] over its own pipeline rooted at its OWN [Argument] leaf
// carrying outerVars and argTag. The [ProduceResults] is kept, unlike the
// one-branch case, because it names the branch's columns: a de-duplicating
// UNION compares rows column by column, so the consumer must project each
// branch onto exactly its declared columns. One [translator] translates every
// branch, so synthetic anonymous names never collide across branches. The
// consumer — the subquery evaluator in cypher/subquery_eval.go — builds and
// seeds each branch separately; the fold records the order and the
// de-duplication mode, and is not a pipeline to build in one piece.
func TranslateSubquery(q ast.Query, outerVars []string, argTag uint32) (LogicalPlan, error) {
	t := &translator{}
	// The subquery is a NEW translator, so its anonymous-variable counter would
	// otherwise restart at zero and mint `__anon_0` for the inner pattern's first
	// anonymous entity — a name the outer scope may ALREADY have bound and which
	// therefore arrives in the seed row (rmp #2507).
	//
	// The collision is silent and it is a wrong ANSWER, not an error. In
	// `MATCH (a)-[:KNOWS]->(x) RETURN COUNT { MATCH (x)-[:KNOWS]->(y) WHERE … }`
	// the outer anonymous relationship is `__anon_0`; the inner one claims the same
	// name, the inner build binds it over the seeded column, and the subquery
	// counts zero. Naming the outer relationship — `-[rr:KNOWS]->` — made the same
	// query answer correctly, which is what identified the cause.
	t.reserveAnonVars(outerVars)
	switch v := q.(type) {
	case *ast.SingleQuery:
		return t.subqueryBranch(v, outerVars, argTag, false)
	case *ast.MultiQuery:
		if len(v.Parts) == 0 {
			return nil, &TranslateError{UnsupportedClause: "empty UNION", Pos: v.Pos}
		}
		left, err := t.subqueryBranch(v.Parts[0], outerVars, argTag, true)
		if err != nil {
			return nil, err
		}
		for _, part := range v.Parts[1:] {
			right, err := t.subqueryBranch(part, outerVars, argTag, true)
			if err != nil {
				return nil, err
			}
			if v.All {
				left = NewUnionAll(left, right)
			} else {
				left = NewUnion(left, right)
			}
		}
		return left, nil
	default:
		return nil, &TranslateError{UnsupportedClause: fmt.Sprintf("subquery body %T", q)}
	}
}

// stripProduceResults returns plan without the terminal [ProduceResults] that
// [translator.returnClause] wraps every projection in.
//
// A subquery body is not a query: its rows are consumed by the EXISTS / COUNT
// driver in cypher/subquery_eval.go, which only asks how many there are, never
// what they are called. [ProduceResults] exists to name and order a RESULT's
// columns, and the physical builder handles it only at the plan ROOT
// (cypher/api.go asserts the root is a *ir.ProduceResults and builds its child),
// so leaving one in the middle of a subquery pipeline would fail the build. It
// changes no cardinality — it drops the hidden ORDER-BY passthrough columns and
// renames the rest — so removing it cannot change the counted quantity.
func stripProduceResults(plan LogicalPlan) LogicalPlan {
	if pr, ok := plan.(*ProduceResults); ok {
		return pr.Child
	}
	return plan
}

// translator is an internal, single-use helper that threads the bottom-up plan
// construction. It carries an anonCounter for generating unique internal variable
// names for anonymous nodes in CREATE patterns (e.g. CREATE ()-[:R]->()).
type translator struct {
	// outerBoundRels carries the relationship-variable names already in
	// scope at the entry of the current matchPattern call that the current
	// MATCH pattern names again (a reused relationship variable); a variable
	// the pattern does not name is not in it (rmp #2921). The
	// VarLengthExpand construction inside matchExpandStepBoundWithFrom
	// reads this so excluded-edge bitsets honour rel vars bound by
	// preceding MATCH/WITH clauses (Match4 [7]) even though those vars
	// are not visible inside the inner-MATCH child subtree (which is
	// rooted at an Argument leaf). matchPattern saves and restores this
	// set per call so nested patterns observe the correct scope.
	outerBoundRels map[string]struct{}
	// clauseRels lists, in pattern order, the relationship variables bound by
	// the path patterns of the current MATCH clause translated so far, fixed and
	// variable-length alike. No match binds one relationship to two relationship
	// patterns of one MATCH, whatever its comma-separated paths share (openCypher
	// 9, Uniqueness; rmp #3778), so every later path is checked against them:
	//
	//   - a path correlated on its leading node sees their columns, and its hops
	//     exclude them ([Expand.SiblingRelVars], [VarLengthExpand.ExcludedRelVars]);
	//   - a path joined by a plain [Apply] does not, and the Apply carries the
	//     check ([Apply.Disjoint]).
	//
	// It is distinct from outerBoundRels: relationships of an earlier clause do
	// not take part unless the pattern names them again. [translator.enterClause]
	// saves and restores both, so a nested pattern has its own scope.
	clauseRels nameView
	// merges records the AST-derived read and write footprint of every MERGE
	// operator this translator built, for the clause-isolation analysis of
	// eagerness.go (rmp #3732): the IR keeps a MERGE pattern only as text.
	merges      map[LogicalPlan]*mergeFootprint
	anonCounter int // monotonic counter for synthetic anonymous-node vars

	// known holds what the translator knows of every plan it has asked about
	// (scope.go). pending and unstable hold the pending writes and the unstable
	// reads of the latest plan of each pipeline, and counted, while one of them is
	// being extended, the plan it already covers (eagerness.go).
	known    map[LogicalPlan]*planFacts
	pending  map[LogicalPlan]*writeSet
	unstable map[LogicalPlan]*readAcc
	counted  LogicalPlan
	// ctx stops the translation when it is done; checks counts the calls of
	// [translator.stopped].
	ctx    context.Context //nolint:containedctx // the translator lives for one call of FromASTContext
	checks uint
}

// anonVarPrefix is the reserved prefix [translator.freshAnonVar] gives every
// synthetic variable it mints. It is not a legal openCypher identifier start, so
// no user variable can collide with one.
const anonVarPrefix = "__anon_"

// freshAnonVar returns a unique internal variable name for an anonymous node
// created in a CREATE clause. The name is prefixed with "__anon_" to avoid
// collisions with user-visible variable names.
//
// Uniqueness holds only WITHIN one translator. A translator that inherits
// variables from an enclosing scope must call [translator.reserveAnonVars] first.
func (t *translator) freshAnonVar() string {
	n := t.anonCounter
	t.anonCounter++
	return anonVarPrefix + strconv.Itoa(n)
}

// subqueryBranch translates one branch of a subquery body onto a fresh
// [Argument] leaf. keepProduceResults is true for a branch of a UNION body; see
// [TranslateSubquery].
func (t *translator) subqueryBranch(q *ast.SingleQuery, outerVars []string, argTag uint32, keepProduceResults bool) (LogicalPlan, error) {
	// The caller does not say what the variables hold; the builder, which knows the
	// columns, drops the check of one that holds nodes ([EntityCheck]).
	outer := viewOf(outerVars)
	arg := t.argument(&planFacts{live: outer, loose: outer}, false, argTag)
	plan := LogicalPlan(arg)
	for _, rc := range q.ReadingClauses {
		var err error
		plan, err = t.readingClause(rc, plan)
		if err != nil {
			return nil, err
		}
	}
	// The body's TRAILING projection is PART of the body, and dropping it was a
	// wrong ANSWER, not a lost optimisation (rmp #2675). Before this line the loop
	// above was the whole function, so `COUNT { MATCH (a)-[:K]->(x) RETURN count(*) }`
	// counted the two matches instead of the one row the aggregation emits, and
	// `COUNT { … RETURN x LIMIT 1 }` counted two instead of one.
	//
	// A WITH was never affected — the parser appends every WITH to ReadingClauses
	// in document order (cypher/parser/visitor.go, VisitMultiPartQ) — so only the
	// trailing RETURN, and with it DISTINCT / ORDER BY / SKIP / LIMIT and any
	// aggregation, was lost.
	//
	// The counted quantity is the row count of the body AFTER its own projection.
	// Read at github.com/neo4j/neo4j, release tag 2026.07.1 (commit
	// f213380f812b820a1b312e2ea52cb3d8f1931ccc),
	// community/cypher/cypher-planner/src/main/scala/org/neo4j/cypher/internal/compiler/ast/convert/plannerQuery/CreateIrExpressions.scala:
	// `case countExpression @ CountExpression(q)` converts the WHOLE body query,
	// then either overrides its final horizon with `AggregatingQueryProjection(count(*))`
	// — permitted only for a `RegularQueryProjection` with `QueryPagination.empty`
	// and `Selections.empty`, a plain projection that cannot change the row count —
	// or, for every other horizon, appends a TAIL carrying that aggregation over the
	// body's own output. Either way count(*) counts the rows the body produces.
	// `case existsExpression @ ExistsExpression(q)` in the same file converts the
	// body with no override at all, so EXISTS is "the body produced at least one
	// row" — which is why an aggregating body, emitting one row even over an empty
	// input, is TRUE and not FALSE.
	if q.Return != nil {
		projected, err := t.returnClause(q.Return, plan)
		if err != nil {
			return nil, err
		}
		if keepProduceResults {
			return projected, nil
		}
		plan = stripProduceResults(projected)
	}
	return plan, nil
}

// reserveAnonVars advances this translator's anonymous-variable counter past
// every `__anon_N` name in vars, so no name it goes on to mint can collide with
// one an enclosing scope already bound (rmp #2507).
//
// It is needed because "unique" is a per-translator property: [FromAST] and
// [TranslateSubquery] each start a counter at zero, and the subquery's seed row
// carries the outer scope's names into the inner one. Only the ORDINAL is read,
// so the suffixed forms the match translator mints (`__anon_N_to_x`,
// `__anon_N_rel_x`, `__anon_N_vle_elem`) reserve their ordinal too — they share
// the same counter and would collide the same way.
func (t *translator) reserveAnonVars(vars []string) {
	for _, v := range vars {
		n, ok := anonVarOrdinal(v)
		if !ok {
			continue
		}
		if n >= t.anonCounter {
			t.anonCounter = n + 1
		}
	}
}

// anonVarOrdinal returns the ordinal N of a name minted by [translator.freshAnonVar],
// with or without one of the suffixes the match translator appends, and reports
// false for every other name.
//
// The digits must follow the prefix IMMEDIATELY. That is what keeps the physical
// builder's own synthetic schema keys — `__anon_rel_3`, `__anon_to_4`,
// `__anon_merge_rel_1` and friends, which are minted against column indices and
// not against this counter — out of the reservation: none of them has a digit in
// that position.
func anonVarOrdinal(name string) (int, bool) {
	rest, found := strings.CutPrefix(name, anonVarPrefix)
	if !found {
		return 0, false
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		// Unreachable for a name freshAnonVar minted; an ordinal wider than an
		// int is not one, so leaving the counter alone is the correct response.
		return 0, false
	}
	return n, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Top-level query dispatch
// ─────────────────────────────────────────────────────────────────────────────

func (t *translator) query(q ast.Query) (LogicalPlan, error) {
	switch v := q.(type) {
	case *ast.SingleQuery:
		return t.singleQuery(v)
	case *ast.MultiQuery:
		return t.multiQuery(v)
	default:
		return nil, &TranslateError{UnsupportedClause: fmt.Sprintf("%T", q)}
	}
}

// multiQuery translates a UNION / UNION ALL of single queries.
func (t *translator) multiQuery(mq *ast.MultiQuery) (LogicalPlan, error) {
	if len(mq.Parts) == 0 {
		return nil, &TranslateError{UnsupportedClause: "empty UNION", Pos: mq.Pos}
	}

	// Translate the first part as the leftmost operand.
	left, err := t.singleQuery(mq.Parts[0])
	if err != nil {
		return nil, err
	}

	// Fold remaining parts left-associatively.
	for _, part := range mq.Parts[1:] {
		if err := t.stopped(); err != nil {
			return nil, err
		}
		right, err := t.singleQuery(part)
		if err != nil {
			return nil, err
		}
		if mq.All {
			left = NewUnionAll(left, right)
		} else {
			left = NewUnion(left, right)
		}
	}
	return left, nil
}

// singleQuery translates a SingleQuery bottom-up:
//  1. Reading clauses build the initial scan/expand/filter tree.
//  2. WITH clauses project and reset scope boundaries.
//  3. Updating clauses layer write operators on top.
//  4. RETURN wraps in Projection + ProduceResults.
func (t *translator) singleQuery(q *ast.SingleQuery) (LogicalPlan, error) {
	// Start with a nil base; the first scan clause sets it.
	return t.singleQueryFrom(q, nil)
}

// singleQueryFrom is [translator.singleQuery] over an existing base plan: the
// first clause reads from plan rather than from nothing. A CALL { … } body is
// translated this way, over the Argument leaf that carries the outer row.
func (t *translator) singleQueryFrom(q *ast.SingleQuery, plan LogicalPlan) (LogicalPlan, error) {

	// For parser-generated MultiPartQ queries, q.LeadingCountSet is true and
	// q.ReadingClauses already contains both the reading clauses and the WITH
	// clauses (as *ast.With nodes) in document order.  q.With is empty.
	// Processing all q.ReadingClauses through t.readingClause — which already
	// dispatches *ast.With via t.withClause — gives the correct evaluation order.
	//
	// For manually-constructed ast.SingleQuery objects (unit tests), q.LeadingCountSet
	// is false and q.With holds the WITH clauses.  Fall back to the legacy
	// "all ReadingClauses first, then q.With" ordering to preserve compat.
	if q.LeadingCountSet {
		// Document-order processing: interleave reading and updating clauses
		// by source position so that queries like CREATE … WITH … RETURN
		// place the CREATE before the WITH (otherwise the WITH runs with
		// no input and the subsequent CREATE re-references the now-bound
		// variable, dropping the actual node creation).
		clauses := make([]orderedClause, 0, len(q.ReadingClauses)+len(q.UpdatingClauses))
		for _, rc := range q.ReadingClauses {
			clauses = append(clauses, orderedClause{pos: positionFromNode(rc), kind: 0, rc: rc})
		}
		for _, uc := range q.UpdatingClauses {
			clauses = append(clauses, orderedClause{pos: positionFromNode(uc), kind: 1, uc: uc})
		}
		sortByPos(clauses)
		for _, c := range clauses {
			var err error
			if c.kind == 0 {
				plan, err = t.readingClause(c.rc, plan)
			} else {
				plan, err = t.updatingClause(c.uc, plan)
			}
			if err != nil {
				return nil, err
			}
		}
	} else {
		for _, rc := range q.ReadingClauses {
			var err error
			plan, err = t.readingClause(rc, plan)
			if err != nil {
				return nil, err
			}
		}
		for _, w := range q.With {
			var err error
			plan, err = t.withClause(w, plan)
			if err != nil {
				return nil, err
			}
		}
		for _, uc := range q.UpdatingClauses {
			var err error
			plan, err = t.updatingClause(uc, plan)
			if err != nil {
				return nil, err
			}
		}
	}

	if q.Return != nil {
		var err error
		plan, err = t.returnClause(q.Return, plan)
		if err != nil {
			return nil, err
		}
	}

	return plan, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Reading clauses
// ─────────────────────────────────────────────────────────────────────────────

// positionFromNode returns the Pos field of any ast.Node that carries one.
// It uses a small type switch over the concrete clause kinds the IR
// translator actually iterates over.
func positionFromNode(n ast.Node) ast.Position {
	switch v := n.(type) {
	case *ast.Match:
		return v.Pos
	case *ast.OptionalMatch:
		return v.Pos
	case *ast.Unwind:
		return v.Pos
	case *ast.With:
		return v.Pos
	case *ast.Call:
		return v.Pos
	case *ast.CallSubquery:
		return v.Pos
	case *ast.Create:
		return v.Pos
	case *ast.Merge:
		return v.Pos
	case *ast.Set:
		return v.Pos
	case *ast.Remove:
		return v.Pos
	case *ast.Delete:
		return v.Pos
	case *ast.DetachDelete:
		return v.Pos
	case *ast.Foreach:
		return v.Pos
	}
	return ast.Position{}
}

// orderedClause is a (reading or updating) clause paired with its source
// position so the singleQuery loop can interleave them by document order.
type orderedClause struct {
	rc   ast.ReadingClause
	uc   ast.UpdatingClause
	kind int // 0=reading, 1=updating
	pos  ast.Position
}

// sortByPos sorts clauses by source-position offset, clauses without a position
// keeping their order.
func sortByPos(s []orderedClause) {
	slices.SortStableFunc(s, func(a, b orderedClause) int { return cmp.Compare(a.pos.Offset, b.pos.Offset) })
}

func (t *translator) readingClause(rc ast.ReadingClause, child LogicalPlan) (LogicalPlan, error) {
	if err := t.stopped(); err != nil {
		return nil, err
	}
	if _, isReturn := rc.(*ast.Return); !isReturn {
		// RETURN isolates itself in returnClause, which has other callers.
		child = t.isolateReads(rc, child)
	}
	switch v := rc.(type) {
	case *ast.Match:
		return t.matchClause(v, child, false)
	case *ast.OptionalMatch:
		return t.optionalMatchClause(v, child)
	case *ast.Unwind:
		return t.unwindClause(v, child)
	case *ast.With:
		return t.withClause(v, child)
	case *ast.Call:
		return t.callClause(v, child)
	case *ast.CallSubquery:
		return t.callSubqueryClause(v, child)
	case *ast.Return:
		return t.returnClause(v, child)
	default:
		return nil, &TranslateError{UnsupportedClause: fmt.Sprintf("%T", rc)}
	}
}

// matchClause translates MATCH. Delegates to translateMatch in match.go.
// optional=true produces OptionalExpand instead of Expand on relationships.
func (t *translator) matchClause(m *ast.Match, child LogicalPlan, optional bool) (LogicalPlan, error) {
	return t.translateMatch(m, child, optional)
}

func (t *translator) optionalMatchClause(m *ast.OptionalMatch, child LogicalPlan) (LogicalPlan, error) {
	return t.translateOptionalMatch(m, child)
}

func (t *translator) unwindClause(u *ast.Unwind, child LogicalPlan) (LogicalPlan, error) {
	return NewUnwindExpr(u.Expr.String(), u.Expr, u.Variable, child), nil
}

// foreachClause translates FOREACH (var IN expr | updatingClause+). It builds a
// correlated inner sub-plan — Argument(outer vars) → Unwind(expr AS var) → the
// body updating clauses — driven once per outer row by the [Foreach] operator,
// whose side-effects are applied while the outer row passes through unchanged
// (FOREACH does not alter the surrounding query's cardinality). Nested FOREACH
// is handled by the recursive updatingClause call.
func (t *translator) foreachClause(f *ast.Foreach, child LogicalPlan) (LogicalPlan, error) {
	tag := nextArgTag()
	var inner LogicalPlan = t.argument(t.facts(child), false, tag)
	inner = NewUnwindExpr(f.Expr.String(), f.Expr, f.Var, inner)
	for _, uc := range f.Body {
		var err error
		inner, err = t.updatingClause(uc, inner)
		if err != nil {
			return nil, err
		}
	}
	return NewForeach(child, inner, tag), nil
}

func (t *translator) callClause(c *ast.Call, child LogicalPlan) (LogicalPlan, error) {
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = a.String()
	}
	yieldVars := make([]string, 0, len(c.Yield))
	sourceNames := make([]string, 0, len(c.Yield))
	for _, yi := range c.Yield {
		name := yi.Name
		if yi.Alias != nil {
			name = *yi.Alias
		}
		yieldVars = append(yieldVars, name)
		sourceNames = append(sourceNames, yi.Name)
	}
	pc := NewProcedureCall(c.Namespace, c.Procedure, args, yieldVars, child)
	pc.YieldSourceNames = sourceNames
	pc.ArgExprs = c.Args
	// A WHERE predicate on the YIELD sub-clause (CALL proc() YIELD x WHERE …)
	// filters the yielded rows, exactly like WITH … WHERE. Lift it as a
	// Selection over the ProcedureCall; without this the predicate was silently
	// dropped and every yielded row survived (#1966).
	if c.Where != nil && c.Where.Predicate != nil {
		return NewSelectionExpr(c.Where.Predicate.String(), c.Where.Predicate, pc), nil
	}
	return pc, nil
}

// callSubqueryClause translates a CALL { … } inline subquery (rmp #2046) into a
// [CallSubquery] over child.
//
// Every branch of the body is translated over its own [Argument] leaf carrying
// the variables live at the call site, so the branch's importing WITH — a plain
// WITH over that Argument — projects exactly the imported variables and drops
// the rest. A branch with no importing WITH sees no outer variable at all (Neo4j
// Cypher 5 manual: outer variables "must be imported explicitly"), so an
// item-less [Projection] is placed over its Argument: it ends the outer scope
// before the branch's first clause, which then binds every name afresh.
func (t *translator) callSubqueryClause(c *ast.CallSubquery, child LogicalPlan) (LogicalPlan, error) {
	outer := t.facts(child)
	branches := ast.QueryBranches(c.Query)
	if len(branches) == 0 {
		return nil, &TranslateError{UnsupportedClause: "empty CALL subquery", Pos: c.Pos}
	}
	all := true
	if mq, ok := c.Query.(*ast.MultiQuery); ok {
		all = mq.All
	}
	tags := make([]uint32, 0, len(branches))
	var (
		inner   LogicalPlan
		columns []string
	)
	for i, b := range branches {
		tag := nextArgTag()
		tags = append(tags, tag)
		var base LogicalPlan = t.argument(outer, false, tag)
		if w, _ := ast.ImportingWith(b); w == nil {
			base = NewProjection(nil, base)
		}
		bp, err := t.singleQueryFrom(b, base)
		if err != nil {
			return nil, err
		}
		if pr, ok := bp.(*ProduceResults); ok && i == 0 {
			columns = pr.Columns
		}
		switch {
		case i == 0:
			inner = bp
		case all:
			inner = NewUnionAll(inner, bp)
		default:
			inner = NewUnion(inner, bp)
		}
	}
	cs := NewCallSubquery(child, inner, tags, columns, branches[0].Return == nil)
	if c.InTransactions {
		cs.InTransactions = true
		switch b := c.BatchSize.(type) {
		case *ast.IntLiteral:
			cs.BatchSize = b.Value
		case nil:
		default:
			cs.BatchSizeExpr = b
		}
	}
	return cs, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// WITH and RETURN
// ─────────────────────────────────────────────────────────────────────────────

func (t *translator) withClause(w *ast.With, child LogicalPlan) (LogicalPlan, error) {
	return t.translateWith(w, child)
}

func (t *translator) returnClause(r *ast.Return, child LogicalPlan) (LogicalPlan, error) {
	child = t.isolateReads(r, child)
	proj := t.expandStar(r.Projection, child)

	// Handle pattern comprehensions first: each comprehension item becomes a
	// RollUpApply layer. rewrittenProj carries the same items with any
	// PatternComprehension nodes replaced by Variable references to the
	// synthetic __pc_N columns, so detectAggregation downstream sees the
	// hoisted form (count(__pc_0)) instead of the raw comprehension.
	planAfterComp, regularItems, rewrittenProj, err := t.projectionsWithComprehensions(proj, child)
	if err != nil {
		return nil, err
	}
	aggProj := proj
	if rewrittenProj != nil {
		aggProj = rewrittenProj
	}

	// When all items were comprehensions, use an empty projection items list.
	var items []ProjectionItem
	if len(regularItems) > 0 {
		items = regularItems
	} else {
		items = projectionItems(proj, t.starProjectionVars(planAfterComp))
	}

	// Detect aggregate functions among non-comprehension items. When present,
	// wrap in EagerAggregation first, then Projection.
	var plan LogicalPlan
	groupBy, groupByExprs, aggs, hasAgg := detectAggregation(aggProj)
	// openCypher allows ORDER BY to reference pre-projection variables
	// that the RETURN itself does not output (e.g. `RETURN [p = (n)--() |
	// p] AS isNew ORDER BY n.time`). Without a hidden passthrough the
	// Sort runs against the post-projection row which has no `n` slot,
	// the sort-key evaluator falls back to NULL, and rows order non-
	// deterministically (Pattern2 [11] flaked between forward and reverse
	// arrows because the time=10 vs time=20 ordering was effectively
	// random). Append hidden projection items for any pre-projection
	// variable referenced by ORDER BY but not already in items; the
	// final ProduceResults below drops them again. Skipped when the
	// projection contains aggregates (and, inside appendOrderByPassthrough,
	// when it is DISTINCT): the sort keys of a collapsing projection read its
	// columns instead ([orderByOverProjection], rmp #3314).
	if !hasAgg {
		items = appendOrderByPassthrough(items, proj, t.facts(planAfterComp).live, true)
	}
	if hasAgg {
		plan = NewEagerAggregationWithExprs(groupBy, groupByExprs, aggs, planAfterComp)
		// When the projection contains aggregates nested inside larger
		// expressions (e.g. `$age + avg(x) - 1000`), rewrite those items so
		// they reference the synthetic __agg_N columns the EagerAggregation
		// emits. Pure bare-aggregate items are returned unchanged.
		if rewritten := rewriteProjectionForAggregation(aggProj); rewritten != nil {
			items = rewritten
		}
		plan = NewProjection(items, plan)
	} else {
		plan = NewProjection(items, planAfterComp)
	}

	// DISTINCT.
	// DISTINCT → ORDER BY → SKIP → LIMIT, canonical openCypher order.
	// applyProjectionTail builds the plan tree bottom-up in that order so
	// the runtime evaluation matches the spec (e.g. SKIP reads from the
	// ordered stream, not the pre-sort one). Sort+Limit fuse into Top only
	// when no SKIP is present. After DISTINCT or aggregation the sort keys
	// read the projected columns (rmp #3314).
	tail := proj
	if hasAgg || proj.Distinct {
		tail = orderByOverProjection(tail)
	}
	plan = applyProjectionTail(plan, tail)

	// Collect output column names for ProduceResults. Hidden items are
	// synthetic ORDER-BY passthroughs (#1805): they are emitted into the row
	// for the Sort to read but must NOT appear as result columns.
	cols := make([]string, 0, len(items))
	for _, it := range items {
		if it.Hidden {
			continue
		}
		cols = append(cols, it.Name)
	}
	return NewProduceResults(cols, plan), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Updating clauses
// ─────────────────────────────────────────────────────────────────────────────

func (t *translator) updatingClause(uc ast.UpdatingClause, child LogicalPlan) (LogicalPlan, error) {
	if err := t.stopped(); err != nil {
		return nil, err
	}
	child = t.isolateWrites(uc, child)
	switch v := uc.(type) {
	case *ast.Create:
		return t.createClause(v, child)
	case *ast.Merge:
		plan, err := t.mergeClause(v, child)
		if err == nil {
			bound := t.facts(child).live
			t.recordMerge(plan, child, &mergeFootprint{reads: clauseReads(v, bound), writes: clauseWrites(v, bound)})
		}
		return plan, err
	case *ast.Set:
		return t.setClause(v, child)
	case *ast.Remove:
		return t.removeClause(v, child)
	case *ast.Delete:
		return t.deleteClause(v, child)
	case *ast.DetachDelete:
		return t.detachDeleteClause(v, child)
	case *ast.Call:
		return t.callClause(v, child)
	case *ast.Foreach:
		return t.foreachClause(v, child)
	default:
		return nil, &TranslateError{UnsupportedClause: fmt.Sprintf("%T", uc)}
	}
	// Write clause implementations are in writes.go.
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// projectionItems converts ast.Projection items into ir.ProjectionItem values.
// When proj.All is true (the openCypher `*` projection), every variable in
// childVars is added to the projection before any explicit items, so
// `RETURN *` and `WITH *` forward all in-scope bindings. childVars supplies
// the user-visible in-scope variables in column order ([starProjectionVars]);
// pass nil when the caller does not have a child plan available.
func projectionItems(proj *ast.Projection, childVars []string) []ProjectionItem {
	if proj == nil {
		return nil
	}
	var items []ProjectionItem
	if proj.All {
		for _, v := range childVars {
			if v == "" {
				continue
			}
			items = append(items, ProjectionItem{
				Name:       v,
				Expression: v,
				Expr:       &ast.Variable{Name: v},
			})
		}
	}
	for _, it := range proj.Items {
		items = append(items, ProjectionItem{
			Name:       projectionColumnName(it),
			Expression: it.Expr.String(),
			Expr:       it.Expr,
		})
	}
	return items
}

// projectionColumnName returns the canonical openCypher column header
// for a single projection item. Priority:
//
//  1. Explicit AS alias.
//  2. Bare variable name (preserves source spelling, e.g. `n`).
//  3. The expression's source text as written ([ast.ProjectionItem.Text]),
//     which the parser records for every unaliased item.
//  4. For an AST without source text, the precedence-aware textual form via exprToColumnName,
//     which avoids the over-parenthesised output of
//     [*ast.BinaryOp.String]. The TCK column-header convention is the
//     unparenthesised source form whenever the AST shape is
//     unambiguous from operator precedence.
func projectionColumnName(it *ast.ProjectionItem) string {
	if it.Alias != nil {
		return *it.Alias
	}
	if v, ok := it.Expr.(*ast.Variable); ok {
		return v.Name
	}
	// An unaliased expression is named by its source text as written
	// (openCypher TCK Return4 [4]–[6], Return6 [6], Graph5 [5]; rmp #3213).
	if it.Text != "" {
		return it.Text
	}
	return exprToColumnName(it.Expr)
}

// exprToColumnName renders an AST expression in the canonical TCK
// column-header form. The implementation walks BinaryOp / UnaryOp
// nodes with operator precedence so a child is only parenthesised
// when its operator binds less tightly than its parent. Non-arithmetic
// expressions fall through to their String() representation, with the
// exception of [*ast.Property] whose receiver is wrapped in parens
// when the receiver itself is not a bare variable (matching the TCK
// canonical form `(list[1]).existing`).
//
// This always re-serialises from the AST node (n.Operator, precedence
// tables below) — it never reads any source-text span. Since rmp #3213 it
// names a column only for an AST that carries no source text
// ([ast.ProjectionItem.Text] empty, i.e. one not built by the parser): a
// parsed unaliased item is named by its text as written, so `RETURN age-1`
// yields the column "age-1". An explicit `AS` alias always overrides both.
func exprToColumnName(e ast.Expression) string {
	var b strings.Builder
	writeColumnName(&b, e)
	return b.String()
}

// writeColumnName writes [exprToColumnName] into b: a chain of operators copies each
// operand once.
func writeColumnName(b *strings.Builder, e ast.Expression) {
	switch n := e.(type) {
	case *ast.BinaryOp:
		prec := binaryOpPrecedence(n.Operator)
		writeOperandName(b, n.Left, prec, true)
		b.WriteString(" " + n.Operator + " ")
		writeOperandName(b, n.Right, prec, false)
	case *ast.UnaryOp:
		// IS NULL / IS NOT NULL are postfix; every other unary operator
		// (NOT, unary -, unary +) is prefix. Postfix operators render as
		// `<operand> <op>`; prefix as `<op><operand>` (NOT requires a
		// space, the arithmetic unaries do not — match the canonical
		// TCK header form).
		postfix := n.Operator == "IS NULL" || n.Operator == "IS NOT NULL"
		if !postfix {
			b.WriteString(n.Operator)
			if n.Operator == "NOT" {
				b.WriteByte(' ')
			}
		}
		// Unary operators have higher precedence than any binary; their
		// operand only needs parens when it is a BinaryOp.
		if _, isBin := n.Operand.(*ast.BinaryOp); isBin {
			b.WriteByte('(')
			writeColumnName(b, n.Operand)
			b.WriteByte(')')
		} else {
			writeColumnName(b, n.Operand)
		}
		if postfix {
			b.WriteString(" " + n.Operator)
		}
	case *ast.Property:
		// `n.x` and chained `a.b.c` keep the bare dotted spelling; only
		// expressions like `(list[1]).x` or `(case … end).x` parenthesise
		// the receiver. Nested Property receivers are themselves bare
		// property chains so they recurse straight through this branch
		// without ever adding parens.
		switch n.Receiver.(type) {
		case *ast.Variable, *ast.Property:
			writeColumnName(b, n.Receiver)
		default:
			b.WriteByte('(')
			writeColumnName(b, n.Receiver)
			b.WriteByte(')')
		}
		b.WriteString("." + n.Key)
	default:
		b.WriteString(e.String())
	}
}

// writeOperandName writes an operand of a binary operator of precedence
// parentPrec, in parentheses when it binds less tightly. isLeft tells the right
// operand of a left-associative parent at equal precedence (`a - (b - c)` differs
// from `a - b - c`).
func writeOperandName(b *strings.Builder, e ast.Expression, parentPrec int, isLeft bool) {
	bin, ok := e.(*ast.BinaryOp)
	if !ok {
		writeColumnName(b, e)
		return
	}
	prec := binaryOpPrecedence(bin.Operator)
	if prec < parentPrec || prec == parentPrec && !isLeft && !operatorIsAssociative(bin.Operator) {
		b.WriteByte('(')
		writeColumnName(b, e)
		b.WriteByte(')')
		return
	}
	writeColumnName(b, e)
}

// binaryOpPrecedence returns the precedence level for a Cypher binary
// operator, with lower numbers binding less tightly. The numbers do
// not need to match any external spec — only the relative ordering
// matters for the parenthesisation decision.
func binaryOpPrecedence(op string) int {
	switch op {
	case "OR":
		return 1
	case "XOR":
		return 2
	case "AND":
		return 3
	case "=", "<>", "<", "<=", ">", ">=":
		return 4
	case "STARTS WITH", "ENDS WITH", "CONTAINS", "IN", "=~":
		return 5
	case "+", "-", "||":
		return 6
	case "*", "/", "%":
		return 7
	case "^":
		return 8
	default:
		return 0 // unknown — always parenthesise
	}
}

// operatorIsAssociative reports whether op is associative — i.e. the
// right operand can elide parens at equal precedence. +, || and *, AND and
// OR are associative; -, /, ^ are not.
func operatorIsAssociative(op string) bool {
	switch op {
	case "+", "||", "*", "AND", "OR", "XOR":
		return true
	}
	return false
}

// relDirection maps an ast.RelDirection to an ir.Direction.
func relDirection(d ast.RelDirection) Direction {
	switch d {
	case ast.RelDirectionOutgoing:
		return DirectionOutgoing
	case ast.RelDirectionIncoming:
		return DirectionIncoming
	default:
		return DirectionBoth
	}
}

// patternVars collects named variables from a PathPattern.
func patternVars(pp *ast.PathPattern) []string {
	if pp == nil {
		return nil
	}
	var vars []string
	if pp.Variable != nil {
		vars = append(vars, *pp.Variable)
	}
	el := pp.Head
	for el != nil {
		if el.Node != nil && el.Node.Variable != nil {
			vars = append(vars, *el.Node.Variable)
		}
		if el.Relationship != nil && el.Relationship.Variable != nil {
			vars = append(vars, *el.Relationship.Variable)
		}
		el = el.Next
	}
	return vars
}

// intExpr attempts to extract a constant int64 from a literal expression.
// Returns 0 and an error when the expression is not an integer literal.
//
// The parser emits *ast.IntLiteral for integer literals that appear inside
// arithmetic expressions, but emits *ast.Variable when the integer appears
// directly in a LIMIT or SKIP position (where the grammar funnels the token
// through the general Symbol rule). Both representations are handled here.
func intExpr(e ast.Expression) (int64, error) {
	if il, ok := e.(*ast.IntLiteral); ok {
		return il.Value, nil
	}
	// The Cypher grammar routes integer literals in LIMIT/SKIP through the
	// Symbol → Variable path when they are the sole atom of the expression.
	// Parse the variable name as an integer in that case.
	if v, ok := e.(*ast.Variable); ok {
		n, err := strconv.ParseInt(v.Name, 10, 64)
		if err == nil {
			return n, nil
		}
	}
	return 0, fmt.Errorf("not a literal int: %T", e)
}
