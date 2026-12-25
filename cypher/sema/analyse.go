package sema

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// IsKnownFunction is an optional hook consulted by [Analyse] to decide
// whether a scalar function-call expression refers to a known function.
// When non-nil, it reports whether the lower-cased qualified function name
// is registered. The argument is the lower-cased qualified name (namespace
// components joined to the function name with '.', e.g. "duration.between").
//
// The hook is intentionally a package-level variable rather than an
// argument so existing call sites do not need to change. It is set by
// cypher/api.init() to a closure that consults the engine's function
// registry; sema fails closed (no UnknownFunction reports) when the
// hook is nil, preserving the pre-hook behaviour.
//
// Hook for cross-package wiring; set once at init.
var IsKnownFunction func(qualifiedLowerName string) bool

// aggregateArguments holds the aggregate functions, by lower-cased name, and the number
// of arguments each takes. `count(*)` has none and is known by its node. The names
// mirror cypher/ir/aggregation.aggFunctions; they are here too, to
// keep the dependency direction sema → ast (sema must not import ir).
var aggregateArguments = map[string]int{
	"count":          1,
	"sum":            1,
	"avg":            1,
	"min":            1,
	"max":            1,
	"collect":        1,
	"stdev":          1,
	"stdevp":         1,
	"percentilecont": 2,
	"percentiledisc": 2,
}

// knownQuantifiers is the set of names that look like function calls
// in the parser but are actually openCypher quantifier predicates over
// a list (`all(x IN xs WHERE p)`, `any(...)`, `none(...)`,
// `single(...)`). They must not be flagged as unknown by the
// function-name check. exists() is not one: the parser rewrites it.
var knownQuantifiers = map[string]bool{
	"all":    true,
	"any":    true,
	"none":   true,
	"single": true,
}

// Analyse runs the scope-analysis pass on q and returns all scope violations
// found. An empty (or nil) slice means the query is scope-clean.
//
// Rules enforced:
//   - MATCH / OPTIONAL MATCH: NodePattern and RelationshipPattern variables are
//     introduced into the current scope. Duplicate variable names within the
//     same scope are an error.
//   - WHERE: references must be defined in the current scope; no new variables.
//   - UNWIND … AS x: introduces x into the current scope.
//   - WITH: acts as a scope boundary — after WITH only the projected names
//     survive. AS aliases create new names; bare variable references must be
//     in scope before the WITH.
//   - RETURN: each projected expression must reference only defined variables.
//   - CREATE / MERGE: pattern variables may be new (introduction) or
//     previously defined (re-use). Re-use of an already-defined variable in
//     CREATE is permitted (bound-node reuse); introducing a duplicate in the
//     same scope is an error.
//   - SET / REMOVE / DELETE: references must be in scope.
//   - CALL … YIELD: each yielded item introduces a new variable.
//   - List comprehension / pattern comprehension: variable binding is local to
//     the comprehension; using it outside is a scope leak.
//   - EXISTS { } / COUNT { } / COLLECT { }: analysed in a child scope; outer
//     variables are visible in every clause of the body, which cannot bind them
//     again, and inner variables do not leak out.
//
// It knows no procedure, so a variable from YIELD has no known type, and asks
// [IsKnownFunction] for a function. [AnalyseWith] uses those of an engine.
func Analyse(q ast.Query) []ScopeError {
	return AnalyseWith(q, Catalogue{})
}

// Catalogue is what the analysis asks of the engine that will run the query. Its
// functions must be read-only lookups; a nil one is not asked.
type Catalogue struct {
	// ProcedureOutput returns the declared kind of an output column of the
	// procedure name in namespace, and false when the procedure or the column is
	// unknown. [expr.KindNull] declares a column of any type.
	ProcedureOutput func(namespace []string, name, column string) (expr.Kind, bool)
	// Functions reports whether a function exists. The name is qualified and in
	// lower case. Aggregates and quantifiers are known without it.
	Functions func(name string) bool
}

// AnalyseWith is [Analyse] with the procedures and functions of cat: a variable from
// YIELD has the type of its column, so `CALL db.labels() YIELD label MATCH (label)` is
// a VariableTypeConflict (rmp #3837), and a function is known when cat has it (rmp
// #3850).
func AnalyseWith(q ast.Query, cat Catalogue) []ScopeError {
	a := &analyser{catalogue: cat}
	a.query(q)
	a.checkCalls(q)
	return a.errs
}

// maxExprDepth is the maximum number of nested BinaryOp/UnaryOp levels that
// checkExpr will recurse into. Operators such as '*' and '-' are deliberately
// excluded from the pre-parse [parser.countBinaryOpTokens] guard (they appear
// structurally in relationship arrows and varlen path patterns), so an
// adversarial query can build an arbitrarily deep BinaryOp spine with those
// operators and drive checkExpr into a Go stack overflow. The depth budget is
// checked at every BinaryOp/UnaryOp entry to stop the recursion before the
// goroutine stack is exhausted. 1 000 is far above any legitimate Cypher
// expression while remaining well within Go's default stack growth limit.
const maxExprDepth = 1000

// analyser holds the mutable state accumulated during the single-pass walk.
type analyser struct {
	scope     *Scope
	errs      []ScopeError
	exprDepth int // current nesting depth of checkExpr BinaryOp/UnaryOp recursion
	catalogue Catalogue
	// returned are the variables the RETURN of the query binds, and columns the
	// names of all its columns.
	returned []returnedVar
	columns  []string
	// projected holds the text of the projected expressions while the WHERE of a
	// WITH that aggregates or is DISTINCT is analysed: what is left of the row that
	// had their variables.
	projected map[string]struct{}
	// outer is the scope around the EXISTS, COUNT or COLLECT subquery whose body is
	// analysed, nil in any other query ([analyser.subquery]).
	outer *Scope
	// grouped holds the text of the grouped properties while the analyser looks for
	// ungrouped variables ([groupingKeys.readsUngrouped]), and is nil otherwise.
	grouped map[string]struct{}
	// aggregates says that the expression analysed may call an aggregate function: it
	// is, or is part of, an item or a sort key of a RETURN or WITH, and is evaluated
	// once for a group. Everywhere else an expression has one row to read (rmp #3889).
	aggregates bool
}

// isKnownFunctionName reports whether a function-call name is acceptable
// at sema time. Aggregates and the function lookup of the [Catalogue], or
// without one the IsKnownFunction hook, are consulted
// in that order; an unset hook short-circuits to "known" so sema does
// not report false positives when the engine wiring is incomplete.
func (a *analyser) isKnownFunctionName(qualifiedLower string) bool {
	if _, ok := aggregateArguments[qualifiedLower]; ok {
		return true
	}
	if knownQuantifiers[qualifiedLower] {
		return true
	}
	if a.catalogue.Functions != nil {
		return a.catalogue.Functions(qualifiedLower)
	}
	if IsKnownFunction == nil {
		return true
	}
	return IsKnownFunction(qualifiedLower)
}

// checkCalls refuses what a call cannot mean, wherever the call is:
//
//   - DISTINCT in the call of a function that is not an aggregate (rmp #4099);
//   - another number of arguments than the aggregate takes (rmp #4106): the engine read
//     the first ones and dropped the rest;
//   - any, all, none or single as a function, `any([x IN list | …])`, which was taken for
//     `any(x IN list WHERE …)` without the part after `|` (rmp #4106).
//
// A function of the host, whatever its name, is none of these
// ([ast.FunctionInvocation.Builtin]).
func (a *analyser) checkCalls(q ast.Query) {
	for n := range ast.Walk(q) {
		fn, ok := n.(*ast.FunctionInvocation)
		if !ok {
			continue
		}
		name := fn.Builtin()
		want, aggregate := aggregateArguments[name]
		switch {
		case fn.Distinct && !aggregate:
			name := strings.Join(append(fn.Namespace[:len(fn.Namespace):len(fn.Namespace)], fn.Name), ".")
			a.error(distinctFunctionError(name, fn.Pos))
		case aggregate && !fn.CountStar && len(fn.Args) != want:
			a.error(argumentCountError(fn.Name, want, len(fn.Args), fn.Pos))
		case knownQuantifiers[name] && !fn.Quantifier:
			a.error(quantifierCallError(fn.Name, fn.Pos))
		}
	}
}

// nested returns the analyser of a query inside the one a analyses, over scope.
func (a *analyser) nested(scope *Scope) *analyser {
	return &analyser{scope: scope, catalogue: a.catalogue, grouped: a.grouped}
}

// subquery returns the analyser of the body of an EXISTS, COUNT or COLLECT subquery.
//
// The variables of the scope of a are visible in every clause of the body, and a WITH
// drops only those the body bound (rmp #3882). No clause of the body may bind one of them
// again ([analyser.checkShadowing]), as two variables would have one name. Neo4j 5.26 has
// both rules; neither the TCK nor CIP2015-05-13-EXISTS covers them. Neo4j also refuses the
// name as an alias of the final RETURN; it is accepted here, as only the sort keys of that
// RETURN can read it, where an alias comes first. The plan follows in
// cypher/ir/subquery_scope.go.
func (a *analyser) subquery() *analyser {
	sub := a.nested(a.scope.Child())
	sub.outer = a.scope
	return sub
}

// checkShadowing reports a clause of a subquery body that binds name anew though the
// outer query has a variable of that name.
func (a *analyser) checkShadowing(name string, pos ast.Position) {
	if a.outer == nil {
		return
	}
	if _, ok := a.outer.Lookup(name); ok {
		a.error(variableAlreadyBoundError(name, pos))
	}
}

// checkAliasShadowing is [analyser.checkShadowing] for the aliases of a WITH. One that
// renames nothing binds nothing.
func (a *analyser) checkAliasShadowing(proj *ast.Projection) {
	for _, it := range proj.Items {
		if it.Alias == nil {
			continue
		}
		if v, ok := it.Expr.(*ast.Variable); !ok || v.Name != *it.Alias {
			a.checkShadowing(*it.Alias, it.Pos)
		}
	}
}

func (a *analyser) error(e *ScopeError) {
	if e != nil {
		a.errs = append(a.errs, *e)
	}
}

// define introduces name into the current scope, which must not hold it yet.
func (a *analyser) define(name string, pos ast.Position, typ string) {
	if a.scope.Define(name, pos, typ) != nil {
		a.error(variableAlreadyBoundError(name, pos))
	}
}

// isBound reports whether name is bound in the current scope chain.
func (a *analyser) isBound(name string) bool {
	_, ok := a.scope.Lookup(name)
	return ok
}

// ─────────────────────────────────────────────────────────────────────────────
// Query dispatch
// ─────────────────────────────────────────────────────────────────────────────

func (a *analyser) query(q ast.Query) {
	switch v := q.(type) {
	case *ast.SingleQuery:
		a.singleQuery(v)
	case *ast.MultiQuery:
		a.multiQuery(v)
	}
}

func (a *analyser) multiQuery(mq *ast.MultiQuery) {
	// Each branch of a UNION is analysed in an independent scope; they do not
	// share variable bindings.
	var union unionColumns
	for _, part := range mq.Parts {
		sub := a.nested(nil)
		sub.singleQuery(part)
		a.errs = append(a.errs, sub.errs...)
		a.error(union.add(part, sub))
	}
}

// unionColumns compares the columns the branches of a UNION return. The parser
// compares the explicit aliases; a `*` and a name without AS need the scope.
type unionColumns struct {
	want []string
	some bool // want is set
}

// add returns the error of branch, analysed by sub, against the first one. A branch
// with an error of its own, or without a RETURN, is not compared.
func (u *unionColumns) add(branch *ast.SingleQuery, sub *analyser) *ScopeError {
	if len(sub.errs) > 0 || branch.Return == nil {
		return nil
	}
	if !u.some {
		u.want, u.some = sub.columns, true
		return nil
	}
	if slices.Equal(u.want, sub.columns) {
		return nil
	}
	return differentColumnsError(u.want, sub.columns, branch.Return.Pos)
}

// singleQuery processes the clauses of a SingleQuery in semantic order.
//
// The AST stores reading, WITH, and updating clauses in three separate
// slices and does not preserve source-level interleaving. The openCypher
// scope rules (WITH boundaries, UNWIND introduction, UpdatingClause
// references) depend on lexical order, so we recover ordering by sorting
// every clause by its [ast.Position]. Clauses with equal positions (e.g.
// programmatically constructed test ASTs that leave Pos zero) preserve
// their original slice order via [sort.SliceStable].
//
// The sorted walk gives correct results for queries such as
//
//	MATCH (n) WITH n CREATE (m) WITH m RETURN m
//
// where MATCH (ReadingClauses), the two WITHs (With), and CREATE
// (UpdatingClauses) interleave at the source level. Without sorting the
// analyser would walk every ReadingClause before any WITH, then every
// UpdatingClause, which silently drops variables that a later WITH would
// otherwise carry into scope.
func (a *analyser) singleQuery(q *ast.SingleQuery) {
	if a.scope == nil {
		a.scope = newScope()
	}

	clauses := orderClauses(q)
	for _, c := range clauses {
		a.dispatchClause(c)
	}
	if q.Return != nil {
		a.returnClause(q.Return)
	}
}

// orderClauses concatenates the three clause slices of q and returns them in
// source order, defined as ascending [ast.Position.Offset]. The sort is
// stable, so clauses with equal Offset (notably zero-Pos test fixtures)
// retain their slice insertion order.
//
// The returned slice's element type is the union interface [ast.Node]
// because Go does not allow a single concrete slice to mix
// [ast.ReadingClause], [ast.UpdatingClause], and *ast.With (each is a
// distinct sealed interface).
func orderClauses(q *ast.SingleQuery) []ast.Node {
	withClauses := q.OtherWith()
	total := len(q.ReadingClauses) + len(withClauses) + len(q.UpdatingClauses)
	if total == 0 {
		return nil
	}
	out := make([]ast.Node, 0, total)
	for _, c := range q.ReadingClauses {
		out = append(out, c)
	}
	for _, c := range withClauses {
		out = append(out, c)
	}
	for _, c := range q.UpdatingClauses {
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return clausePos(out[i]).Offset < clausePos(out[j]).Offset
	})
	return out
}

// clausePos returns the [ast.Position] of a clause node, using a type
// switch over every concrete clause that may appear in
// [ast.SingleQuery.ReadingClauses], [ast.SingleQuery.UpdatingClauses], or
// [ast.SingleQuery.With]. Unknown nodes return the zero Position so they
// sort first; this is a defensive default that should never trigger in
// well-formed ASTs.
func clausePos(n ast.Node) ast.Position {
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
	case *ast.Return:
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

// dispatchClause routes a clause node from the source-ordered walk produced
// by [orderClauses] to the appropriate handler. The three clause families
// (reading / updating / WITH) are dispatched by concrete type rather than
// by interface so the existing handlers are reused verbatim.
func (a *analyser) dispatchClause(n ast.Node) {
	switch v := n.(type) {
	case *ast.Match:
		a.matchClause(v)
	case *ast.OptionalMatch:
		a.optionalMatchClause(v)
	case *ast.Unwind:
		a.unwindClause(v)
	case *ast.With:
		a.withClause(v)
	case *ast.Call:
		a.callClause(v)
	case *ast.CallSubquery:
		a.callSubqueryClause(v)
	case *ast.Create:
		a.createClause(v)
	case *ast.Merge:
		a.mergeClause(v)
	case *ast.Set:
		a.setClause(v)
	case *ast.Remove:
		a.removeClause(v)
	case *ast.Delete:
		a.deleteClause(v)
	case *ast.DetachDelete:
		a.detachDeleteClause(v)
	case *ast.Foreach:
		a.foreachClause(v)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Reading clauses
// ─────────────────────────────────────────────────────────────────────────────
// Individual reading-clause handlers (matchClause, optionalMatchClause,
// unwindClause, callClause, withClause) are invoked by [analyser.dispatchClause]
// after [orderClauses] sorts every clause by source position.

func (a *analyser) matchClause(m *ast.Match) {
	a.patternIntroduce(m.Pattern)
	if m.Where != nil {
		a.whereClause(m.Where)
	}
	a.checkPatternParameterProps(m.Pattern)
	a.checkNonEmptyRelTypesAndLabels(m.Pattern)
}

func (a *analyser) optionalMatchClause(m *ast.OptionalMatch) {
	a.patternIntroduce(m.Pattern)
	if m.Where != nil {
		a.whereClause(m.Where)
	}
	a.checkPatternParameterProps(m.Pattern)
	a.checkNonEmptyRelTypesAndLabels(m.Pattern)
}

func (a *analyser) unwindClause(u *ast.Unwind) {
	// The source expression is evaluated in the current scope.
	a.checkExpr(u.Expr)
	// The AS variable is introduced into the current scope.
	a.checkShadowing(u.Variable, u.Pos)
	a.define(u.Variable, u.Pos, a.elementType(u.Expr))
}

// elementType returns the static type of the elements of the list e, in the terms of
// [analyser.inferProjectedType]: that of the elements of a list literal when they
// agree, "value" when they differ and none can be a graph element, and "any" for
// every other expression. A null element says nothing.
func (a *analyser) elementType(e ast.Expression) string {
	ll, ok := e.(*ast.ListLiteral)
	if !ok {
		return "any"
	}
	typ := ""
	for _, el := range ll.Elements {
		if _, isNull := el.(*ast.NullLiteral); isNull {
			continue
		}
		switch t := a.inferProjectedType(el); {
		case typ == "" || t == typ:
			typ = t
		case isPlainValue(typ) && isPlainValue(t):
			typ = "value"
		default:
			return "any"
		}
	}
	if typ == "" {
		return "any"
	}
	return typ
}

// isPlainValue reports whether a value of the static type typ is no graph element.
func isPlainValue(typ string) bool {
	switch typ {
	case "scalar", "list", "map", "value":
		return true
	}
	return false
}

func (a *analyser) withClause(w *ast.With) {
	// `WITH *` (Projection.All) preserves every binding currently in scope
	// — it is a pass-through projection. We must not reset the scope, only
	// validate the WHERE predicate. The items after the `*` add bindings. Every
	// variable is a grouping key, so none can be ungrouped or undefined after an
	// aggregation.
	if w.Projection.All {
		a.itemsAfterStar(w.Projection)
		if w.Where != nil {
			a.whereClause(w.Where)
		}
		for _, s := range w.Projection.OrderBy {
			a.checkProjected(s.Expr)
		}
		a.checkProjectionSkipLimit("SKIP", w.Projection.Skip)
		a.checkProjectionSkipLimit("LIMIT", w.Projection.Limit)
		return
	}

	a.checkAliasShadowing(w.Projection)

	// 1. Evaluate each projected expression against the pre-WITH scope.
	//    (AS aliases are not yet in scope.)
	type projection struct {
		expr  ast.Expression
		alias *string
		pos   ast.Position
		typ   string // in the scope before the WITH
	}
	projs := make([]projection, 0, len(w.Projection.Items))
	for _, item := range w.Projection.Items {
		a.checkProjected(item.Expr)
		a.checkWithItemNamed(item)
		projs = append(projs, projection{item.Expr, item.Alias, item.Pos, a.inferProjectedType(item.Expr)})
	}

	// 2. WHERE and ORDER BY on WITH are both evaluated in a scope that
	//    includes BOTH the pre-WITH names AND the projection aliases, unless
	//    the projection collapses rows (see step 4).
	//    openCypher allows patterns such as
	//
	//        OPTIONAL MATCH (a)-[r:KNOWS]->(c)
	//        WITH c WHERE r IS NULL
	//
	//    where the WHERE filters by a pre-WITH variable, and similarly
	//
	//        MATCH (n) WITH n.name AS name ORDER BY n.age
	//
	//    is invalid because n.age references n which was NOT projected.
	//
	//    Wait — n IS in the pre-WITH scope (MATCH introduced it). The scope
	//    that ORDER BY sees is the same as WHERE: pre-WITH names plus the new
	//    projection aliases. We therefore introduce the alias names BEFORE the
	//    scope reset and validate both WHERE and ORDER BY against the merged
	//    scope. The reset that follows drops the pre-WITH names so subsequent
	//    clauses only see projected ones.
	for _, p := range projs {
		// Redeclaration is not an error here — the post-reset block below
		// records the canonical introduction (and its error, if any).
		a.introduceAlias(p.expr, p.alias, p.pos, p.typ)
	}

	collapses := collapsesRows(w.Projection)
	if w.Where != nil && !collapses {
		a.whereClause(w.Where)
	}
	// ORDER BY sees the merged scope (pre-WITH names + aliases), or the
	// projected columns alone when the projection collapses rows.
	if collapses && len(w.Projection.OrderBy) > 0 {
		cols := make([]returnedVar, 0, len(projs))
		for _, p := range projs {
			if name := projectedName(p.expr, p.alias); name != "" {
				cols = append(cols, returnedVar{name, p.typ})
			}
		}
		a.checkOrderByAfterCollapse(w.Projection, cols)
	} else {
		for _, s := range w.Projection.OrderBy {
			a.checkProjected(s.Expr)
		}
	}
	// InvalidAggregation: an ORDER BY item containing an aggregation
	// function is only legal when the projection itself contains an
	// aggregation. Otherwise the aggregation has no group to fold over.
	a.checkOrderByAggregation(w.Projection)
	a.checkAmbiguousAggregation(w.Projection)
	a.checkNestedAggregation(w.Projection)

	// 3. Reset scope: only projected names survive.
	a.scope.reset()
	a.scope.parent = a.outer

	for _, p := range projs {
		name := projectedName(p.expr, p.alias)
		if name == "" {
			// Non-nameable projection (e.g. a literal): skip.
			continue
		}
		if a.scope.Define(name, p.pos, p.typ) != nil {
			a.error(columnNameConflictError(name, p.pos))
		}
	}
	a.checkProjectionSkipLimit("SKIP", w.Projection.Skip)
	a.checkProjectionSkipLimit("LIMIT", w.Projection.Limit)

	// 4. After an aggregation or a DISTINCT no row has the pre-WITH variables:
	//    WHERE sees the projected names and may repeat a projected expression, as
	//    ORDER BY does ([analyser.checkOrderByAfterCollapse]) (rmp #3845).
	if w.Where != nil && collapses {
		a.projected = projectedTexts(w.Projection)
		a.whereClause(w.Where)
		a.projected = nil
	}
}

// collapsesRows reports whether proj gives one row for several: it aggregates or is
// DISTINCT.
func collapsesRows(proj *ast.Projection) bool {
	return proj.Distinct || slices.ContainsFunc(proj.Items, func(it *ast.ProjectionItem) bool {
		return containsAggregation(it.Expr)
	})
}

// projectedTexts returns the text of every expression proj projects.
func projectedTexts(proj *ast.Projection) map[string]struct{} {
	out := make(map[string]struct{}, len(proj.Items))
	for _, item := range proj.Items {
		if item.Expr != nil {
			out[item.Expr.String()] = struct{}{}
		}
	}
	return out
}

// inferListElementType returns a coarse element-type tag for a ListLiteral
// when the list is homogeneously typed across a primitive literal kind, or
// "" when the list is empty, mixed, or carries non-literal elements. Used by
// the quantifier predicate check to surface
// `none(x IN ['a'] WHERE x % 2 = 0)`-style type mismatches at compile time.
func inferListElementType(e ast.Expression) string {
	ll, ok := e.(*ast.ListLiteral)
	if !ok || ll == nil || len(ll.Elements) == 0 {
		return ""
	}
	var kind string
	for _, el := range ll.Elements {
		var k string
		switch el.(type) {
		case *ast.IntLiteral:
			k = "integer"
		case *ast.FloatLiteral:
			k = "float"
		case *ast.StringLiteral:
			k = "string"
		case *ast.BoolLiteral:
			k = "boolean"
		case *ast.NullLiteral:
			// Null does not constrain the element kind.
			continue
		default:
			return ""
		}
		if kind == "" {
			kind = k
		} else if kind != k {
			// Mix integer/float as "number".
			if (kind == "integer" && k == "float") || (kind == "float" && k == "integer") {
				kind = "number"
				continue
			}
			return ""
		}
	}
	if kind == "integer" || kind == "float" {
		return "number"
	}
	return kind
}

// checkQuantifierPredicateTypes validates that the predicate of a
// quantifier list comprehension is compatible with the source list's
// element type. The check is intentionally narrow — it only fires when
// the source is a homogeneously-typed ListLiteral and the predicate uses
// an arithmetic operator (% / * - ^) on the bound variable. These
// require a Number; one of them with a String / Boolean element kind raises
// InvalidArgumentType per openCypher TCK Quantifier1-4. `+` also joins
// strings, `x + 'b'` and `'b' + x` with a boolean x included, so it is left to
// the evaluation, which knows both operands (rmp #4110).
func (a *analyser) checkQuantifierPredicateTypes(lc *ast.ListComprehension, pos ast.Position) {
	if lc == nil || lc.Predicate == nil {
		return
	}
	elemKind := inferListElementType(lc.Source)
	if elemKind == "" || elemKind == "number" {
		// Unknown or numeric: arithmetic is fine; no check fires.
		return
	}
	// elemKind ∈ {"string", "boolean"} — arithmetic on the bound var is
	// statically invalid.
	if quantifierPredicateUsesArithOn(lc.Predicate, lc.Variable) {
		a.error(invalidBooleanOperandError(".", "non-number", pos))
	}
}

// quantifierPredicateUsesArithOn reports whether e contains a binary
// arithmetic operator (% / * - ^) where one operand references the
// loop-bound variable named varName. The walker descends into BinaryOp,
// UnaryOp, FunctionInvocation, list/map literals, and case expressions so
// the typical TCK predicates `x % 2 = 0`, `x * 2 = 4` are all caught.
func quantifierPredicateUsesArithOn(e ast.Expression, varName string) bool { // structural walker
	if e == nil {
		return false
	}
	switch n := e.(type) {
	case *ast.BinaryOp:
		switch n.Operator {
		case "%", "/", "*", "-", "^":
			if isVarRef(n.Left, varName) || isVarRef(n.Right, varName) {
				return true
			}
		}
		return quantifierPredicateUsesArithOn(n.Left, varName) ||
			quantifierPredicateUsesArithOn(n.Right, varName)
	case *ast.UnaryOp:
		return quantifierPredicateUsesArithOn(n.Operand, varName)
	case *ast.FunctionInvocation:
		for _, arg := range n.Args {
			if quantifierPredicateUsesArithOn(arg, varName) {
				return true
			}
		}
	case *ast.SubscriptExpr:
		return quantifierPredicateUsesArithOn(n.Expr, varName) ||
			quantifierPredicateUsesArithOn(n.Index, varName)
	case *ast.SliceExpr:
		return quantifierPredicateUsesArithOn(n.Expr, varName) ||
			quantifierPredicateUsesArithOn(n.From, varName) ||
			quantifierPredicateUsesArithOn(n.To, varName)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if quantifierPredicateUsesArithOn(el, varName) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, val := range n.Values {
			if quantifierPredicateUsesArithOn(val, varName) {
				return true
			}
		}
	case *ast.CaseExpression:
		if quantifierPredicateUsesArithOn(n.Subject, varName) ||
			quantifierPredicateUsesArithOn(n.ElseExpr, varName) {
			return true
		}
		for _, alt := range n.Alternatives {
			if quantifierPredicateUsesArithOn(alt.Condition, varName) ||
				quantifierPredicateUsesArithOn(alt.Consequent, varName) {
				return true
			}
		}
	}
	return false
}

// isVarRef reports whether e is a Variable referencing the named binding.
func isVarRef(e ast.Expression, name string) bool {
	v, ok := e.(*ast.Variable)
	return ok && v.Name == name
}

// inferProjectedType returns a coarse static type for a WITH/RETURN
// projection expression so a subsequent pattern introduction
// (`MATCH (n)`, `MATCH (a)-[r]->(b)`) can detect a type conflict when
// the alias was previously bound to a non-graph-element value.
//
// Recognised types: "node", "relationship", "path", "map" (literal map
// expression, supports property access at runtime), "list", "scalar"
// (string / int / float / bool — no property access), "value" (some value that is no
// graph element: an operation, a stored property, the result of a function), and
// "any" (unknown, which conflicts with nothing: the value may be an entity). A variable has the type
// it has in the current scope: `WITH r` and `WITH r AS s` project the same value. A
// variable-length relationship variable is projected as the list it holds.
func (a *analyser) inferProjectedType(e ast.Expression) string {
	switch e := e.(type) {
	case *ast.Variable:
		if sym, ok := a.scope.Lookup(e.Name); ok {
			if sym.Type == relListType {
				return "list"
			}
			return sym.Type
		}
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral:
		return "scalar"
	case *ast.ListLiteral, *ast.ListComprehension, *ast.PatternComprehension:
		return "list"
	case *ast.MapLiteral, *ast.MapProjection:
		return "map"
	case *ast.BinaryOp, *ast.UnaryOp, *ast.LabelPredicate, *ast.SliceExpr, *ast.PathPattern,
		*ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		return "value"
	case *ast.Property:
		// An entity stores no entity, and neither does a temporal or a point; a map may.
		switch a.inferProjectedType(e.Receiver) {
		case "node", "relationship", "value":
			return "value"
		}
	case *ast.CaseExpression:
		results := make([]ast.Expression, 0, len(e.Alternatives)+1)
		for _, alt := range e.Alternatives {
			results = append(results, alt.Consequent)
		}
		return a.plainType(append(results, e.ElseExpr)...)
	case *ast.FunctionInvocation:
		return a.resultType(e)
	case *ast.NullLiteral:
		// NULL is a wildcard; do not constrain downstream pattern use.
		return "any"
	}
	return "any"
}

// resultType returns the static type of the result of the call fn, in the terms of
// [analyser.inferProjectedType]. It is "any" for a function of the host and for one that
// may give back an entity it was given.
func (a *analyser) resultType(fn *ast.FunctionInvocation) string {
	switch fn.Builtin() {
	case "collect":
		return "list"
	case "startnode", "endnode":
		return "node"
	case "min", "max", "coalesce":
		return a.plainType(fn.Args...)
	case "count", "sum", "avg", "stdev", "stdevp", "percentilecont", "percentiledisc",
		"all", "any", "none", "single", "exists",
		"id", "elementid", "type", "labels", "keys", "size", "length",
		"abs", "ceil", "floor", "round", "sign", "sqrt", "exp", "log", "log10", "e", "pi", "rand",
		"sin", "cos", "tan", "asin", "acos", "atan", "atan2", "degrees", "radians",
		"toboolean", "tofloat", "tointeger", "tostring",
		"tolower", "toupper", "trim", "ltrim", "rtrim", "left", "right", "replace", "split", "substring",
		"date", "datetime", "localdatetime", "time", "localtime", "duration", "timestamp",
		"point", "distance", "randomuuid", "range":
		return "value"
	}
	return "any"
}

// plainType returns "value" when none of es, nulls aside, can be a graph element, and
// "any" otherwise.
func (a *analyser) plainType(es ...ast.Expression) string {
	typ := "any"
	for _, e := range es {
		if _, isNull := e.(*ast.NullLiteral); e == nil || isNull {
			continue
		}
		if !isPlainValue(a.inferProjectedType(e)) {
			return "any"
		}
		typ = "value"
	}
	return typ
}

// checkWithItemNamed reports a WITH item without a name. openCypher 9 §5.1.2: every
// WITH item must be either a bare Variable (whose name becomes the projected name)
// or aliased via AS. A complex expression without an alias has no downstream name
// and must be rejected at compile time.
func (a *analyser) checkWithItemNamed(item *ast.ProjectionItem) {
	if _, isVar := item.Expr.(*ast.Variable); item.Alias == nil && !isVar {
		a.error(noExpressionAliasError(item.Pos))
	}
}

// itemsAfterStar analyses the items of a WITH that follow its `*` and binds their
// names beside those in scope, none of which they may repeat. It does not write the
// `*` out: a chain of such clauses would cost the square of its length.
func (a *analyser) itemsAfterStar(proj *ast.Projection) {
	types := make([]string, len(proj.Items))
	for i, item := range proj.Items {
		a.checkProjected(item.Expr)
		a.checkWithItemNamed(item)
		types[i] = a.inferProjectedType(item.Expr)
	}
	for i, item := range proj.Items {
		name := projectedName(item.Expr, item.Alias)
		switch {
		case name == "":
		case a.isBound(name):
			a.error(columnNameConflictError(name, item.Pos))
		default:
			a.define(name, item.Pos, types[i])
		}
	}
	a.checkNestedAggregation(proj)
	a.checkOrderByAggregation(proj)
}

// introduceAlias binds the alias of a projection item to the type its expression
// has, for the WHERE and ORDER BY of the clause (rmp #3836). It hides a variable of
// that name bound before the clause. An item that projects a variable under its own
// name changes nothing.
func (a *analyser) introduceAlias(e ast.Expression, alias *string, pos ast.Position, typ string) {
	name := projectedName(e, alias)
	if v, ok := e.(*ast.Variable); name == "" || ok && v.Name == name {
		return
	}
	a.scope.redefine(name, pos, typ)
}

// expandStar returns proj with a `*` that items follow written out as the variables
// it stands for. A lone `*` stays as it is.
func (a *analyser) expandStar(proj *ast.Projection) *ast.Projection {
	if !proj.All || len(proj.Items) == 0 {
		return proj
	}
	out := *proj
	out.All, out.Items = false, nil
	for _, name := range a.scope.visible() {
		out.Items = append(out.Items, &ast.ProjectionItem{Pos: proj.Pos, Expr: &ast.Variable{Name: name, Pos: proj.Pos}})
	}
	out.Items = append(out.Items, proj.Items...)
	return &out
}

// projectedName returns the variable name that a WITH/RETURN projection item
// introduces into the new scope:
//   - If there is an AS alias, the alias wins.
//   - Otherwise, if the expression is a bare Variable, its name is used.
//   - Otherwise returns "" (no name is introduced).
func projectedName(e ast.Expression, alias *string) string {
	if alias != nil {
		return *alias
	}
	if v, ok := e.(*ast.Variable); ok {
		return v.Name
	}
	return ""
}

func (a *analyser) callClause(c *ast.Call) {
	// Arguments are evaluated in the current scope.
	for _, arg := range c.Args {
		a.checkExpr(arg)
	}
	// YIELD items introduce new variables.
	for _, item := range c.Yield {
		name := item.Name
		if item.Alias != nil {
			name = *item.Alias
		}
		a.checkShadowing(name, item.Pos)
		a.define(name, item.Pos, a.yieldType(c, item.Name))
	}
	if c.Where != nil {
		a.whereClause(c.Where)
	}
}

// yieldType returns the static type of the output column of the procedure c calls,
// in the terms of [analyser.inferProjectedType].
func (a *analyser) yieldType(c *ast.Call, column string) string {
	if a.catalogue.ProcedureOutput == nil {
		return "any"
	}
	kind, ok := a.catalogue.ProcedureOutput(c.Namespace, c.Procedure, column)
	if !ok {
		return "any"
	}
	switch kind {
	case expr.KindNode:
		return "node"
	case expr.KindRelationship:
		return "relationship"
	case expr.KindPath:
		return "path"
	case expr.KindList:
		return "list"
	case expr.KindMap:
		return "map"
	case expr.KindInteger, expr.KindFloat, expr.KindString, expr.KindBool:
		return "scalar"
	case expr.KindNull:
		return "any"
	default:
		return "value" // a temporal value: no graph element, but it has properties
	}
}

// callSubqueryClause analyses a CALL { … } inline subquery (rmp #2046).
//
// Each branch of the body is analysed in a scope of its own that starts EMPTY:
// an outer variable is visible inside only when the branch imports it through
// its importing WITH ([ast.ImportingWith]), which must name variables of the
// enclosing scope. Every name a returning branch binds becomes a variable of
// the enclosing scope after the clause, and must not already be one: "The
// subquery cannot return a variable name which already exists in the outer
// scope" (Neo4j Cypher 5 manual, CALL subqueries). The branches of a UNION return
// the same columns ([unionColumns]), so the first one names them.
//
// A returned variable keeps the type it has in the body, as through a WITH
// (rmp #3827); one whose type differs between the branches of a UNION is "any".
func (a *analyser) callSubqueryClause(c *ast.CallSubquery) {
	var returned []returnedVar
	types := map[string]string{}
	var union unionColumns
	for i, branch := range ast.QueryBranches(c.Query) {
		sub := a.nested(newScope())
		if w, names := ast.ImportingWith(branch); w != nil {
			for j, name := range names {
				sym, ok := a.scope.Lookup(name)
				if !ok {
					a.error(undefinedVarError(name, w.Projection.Items[j].Pos))
					continue
				}
				// A duplicate import (`WITH a, a`) is reported by the WITH itself.
				_ = sub.scope.Define(name, sym.Pos, sym.Type)
			}
		}
		sub.singleQuery(branch)
		a.errs = append(a.errs, sub.errs...)
		a.error(union.add(branch, sub))
		if branch.Return == nil {
			continue
		}
		if i == 0 {
			returned = sub.returned
		}
		for _, v := range sub.returned {
			if typ, seen := types[v.name]; i > 0 && (!seen || typ != v.typ) {
				v.typ = "any"
			}
			types[v.name] = v.typ
		}
	}
	for _, v := range returned {
		name := v.name
		if _, exists := a.scope.Lookup(name); exists {
			a.error(&ScopeError{
				Kind:    KindVariableAlreadyBound,
				Pos:     c.Pos,
				Message: fmt.Sprintf("variable %q already exists in the outer scope; a CALL subquery cannot return it", name),
			})
			continue
		}
		a.define(name, c.Pos, types[name])
	}
}

// returnedVar is a variable a RETURN projection binds, with its static type.
type returnedVar struct{ name, typ string }

// returnedVars lists the variables the RETURN projection p binds, with the types
// they have before the clause: each item's alias, or the name of a bare variable
// item, and for a lone `*` every variable of the query.
func (a *analyser) returnedVars(p *ast.Projection) []returnedVar {
	var out []returnedVar
	if p.All {
		names := a.scope.Names()
		sort.Strings(names)
		for _, name := range names {
			out = append(out, returnedVar{name, a.inferProjectedType(&ast.Variable{Name: name})})
		}
	}
	for _, item := range p.Items {
		if name := projectedName(item.Expr, item.Alias); name != "" {
			out = append(out, returnedVar{name, a.inferProjectedType(item.Expr)})
		}
	}
	return out
}

// columnNames lists the columns the RETURN projection p has: those of a `*`, then for
// each item its alias, the name of a bare variable, or its text as written.
func (a *analyser) columnNames(p *ast.Projection) []string {
	var out []string
	if p.All {
		out = a.scope.visible()
	}
	for _, item := range p.Items {
		name := projectedName(item.Expr, item.Alias)
		if name == "" {
			name = item.Text
		}
		if name == "" {
			name = item.Expr.String()
		}
		out = append(out, name)
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Updating clauses
// ─────────────────────────────────────────────────────────────────────────────
// Individual updating-clause handlers are invoked by [analyser.dispatchClause]
// after [orderClauses] sorts every clause by source position.

func (a *analyser) createClause(c *ast.Create) {
	// Detect bound-node augmentation BEFORE patternIntroduce defines the new
	// occurrences in the scope. A node pattern whose variable is already in
	// scope AND declares new labels or properties is rejected as
	// VariableAlreadyBound.
	a.checkCreateNoRebind(c.Pattern)
	// CREATE-specific relationship checks: every relationship pattern
	// must have exactly one type and an explicit direction. Zero types,
	// union types, variable-length and undirected relationships are all
	// rejected, as is a relationship an earlier clause bound.
	a.checkCreateRelationshipTypes(c.Pattern, true)
	if c.Pattern != nil {
		a.checkCreationOrder(c.Pattern.Paths)
	}
	// CREATE introduces new variables from the pattern.
	a.patternIntroduce(c.Pattern)
	a.checkNonEmptyRelTypesAndLabels(c.Pattern)
}

// checkCreationOrder reports a property map of a CREATE or MERGE pattern that needs
// its own element, directly or through the maps of others: `CREATE (a {k: a.j})`,
// `CREATE (a {k: b.k}), (b {k: a.k})`, `CREATE (a {k: r.k})-[r:R]->()`. The variable is
// not bound when the map is evaluated, whatever the order of creation (rmp #3849). It
// runs before the pattern's variables enter the scope.
func (a *analyser) checkCreationOrder(paths []*ast.PathPattern) {
	type step struct {
		props ast.Expression
		needs []int // the endpoints of a relationship, the elements of a path
	}
	var steps []step
	defs := map[string]int{}
	add := func(name *string, s step) int {
		steps = append(steps, s)
		i := len(steps) - 1
		if name != nil && !a.isBound(*name) {
			if first, seen := defs[*name]; seen {
				return first
			}
			defs[*name] = i
		}
		return i
	}
	for _, pp := range paths {
		if pp == nil {
			continue
		}
		var all []int
		prev := -1
		for el := pp.Head; el != nil; el = el.Next {
			if el.Node == nil {
				continue
			}
			node := add(el.Node.Variable, step{props: el.Node.Properties})
			all = append(all, node)
			if rp := el.Relationship; rp != nil && prev >= 0 {
				all = append(all, add(rp.Variable, step{props: rp.Properties, needs: []int{prev, node}}))
			}
			prev = node
		}
		if pp.Variable != nil {
			add(pp.Variable, step{needs: all})
		}
	}

	const visiting, done = 1, 2
	state := make([]byte, len(steps))
	// visit orders step i after what it needs. It reports a map that closes a cycle,
	// and returns false when the cycle closes at an element without a map to blame.
	var visit func(i int) bool
	visit = func(i int) bool {
		if state[i] != 0 {
			return state[i] == done
		}
		state[i] = visiting
		ordered := true
		for _, j := range steps[i].needs {
			ordered = visit(j) && ordered
		}
		if steps[i].props != nil {
			for n := range ast.Walk(steps[i].props) {
				v, ok := n.(*ast.Variable)
				if !ok {
					continue
				}
				if j, ok := defs[v.Name]; ok && !visit(j) {
					a.error(undefinedVarError(v.Name, v.Pos))
				}
			}
		}
		state[i] = done
		return ordered
	}
	for i := range steps {
		visit(i)
	}
}

// checkMergeNoRebind is the MERGE counterpart of checkCreateNoRebind. Two
// situations are rejected as VariableAlreadyBound per openCypher 9 §3.5.2:
//
//  1. A standalone bound node as the whole pattern (MERGE (a) where a is
//     already bound is a no-op the spec forbids).
//  2. A node pattern that references an already-bound variable while
//     adding new label predicates or a property map. The bound entity
//     already has its labels and properties set; MERGE may not impose
//     additional ones.
//
// Reusing a bound variable as an endpoint of a relationship in MERGE without
// new attributes is legal — that is how MERGE attaches new relationships to
// existing nodes.
func (a *analyser) checkMergeNoRebind(pp *ast.PathPattern) {
	if pp == nil {
		return
	}
	standalone := pp.Head != nil && pp.Head.Next == nil && pp.Head.Node != nil
	if standalone {
		np := pp.Head.Node
		if np.Variable == nil {
			return
		}
		name := *np.Variable
		if _, alreadyInScope := a.scope.Lookup(name); alreadyInScope {
			a.error(variableAlreadyBoundError(name, np.Pos))
			return
		}
	}
	// Walk every node pattern in the path; flag any bound-variable
	// re-use that adds new labels or properties. Track within-pattern
	// occurrences so the second `(a:Bar)` in `(a)-[r:KNOWS]->(a:Bar)`
	// also trips the check.
	seen := map[string]struct{}{}
	el := pp.Head
	for el != nil {
		if np := el.Node; np != nil && np.Variable != nil {
			name := *np.Variable
			_, alreadyInScope := a.scope.Lookup(name)
			_, alreadyInPattern := seen[name]
			bound := alreadyInScope || alreadyInPattern
			hasNewAttrs := len(np.Labels) > 0 || np.Properties != nil
			if bound && hasNewAttrs {
				a.error(variableAlreadyBoundError(name, np.Pos))
			}
			seen[name] = struct{}{}
		}
		el = el.Next
	}
}

// checkPathPropertyExprs runs the expression checker over the inline property maps
// of pp, whose variables are in scope: without it an undefined variable in a map
// reads as null and the pattern matches nothing (rmp #3845). A projected expression
// does not stand for its column there ([analyser.projected]): the planner leaves
// patterns as they are. It has no group either, so no aggregate may stand in it.
func (a *analyser) checkPathPropertyExprs(pp *ast.PathPattern) {
	if pp == nil {
		return
	}
	projected := a.projected
	a.projected = nil
	for el := pp.Head; el != nil; el = el.Next {
		if np := el.Node; np != nil && np.Properties != nil {
			a.checkPerRow(np.Properties)
		}
		if rp := el.Relationship; rp != nil && rp.Properties != nil {
			a.checkPerRow(rp.Properties)
		}
	}
	a.projected = projected
}

// checkCreateNoRebind walks every node pattern in pat and reports a
// KindVariableAlreadyBound error in two situations:
//
//  1. A node pattern whose variable is already bound (by an earlier
//     clause or by an earlier occurrence in this same pattern) carries
//     new labels or properties. The bound entity already has its label
//     and property set; CREATE may not augment them.
//  2. A single-node path pattern (no relationships in the path) refers
//     to an already bound variable, with or without new attributes —
//     this is a no-op that openCypher 9 §3.5.1 still rejects as
//     "Cannot create a node that is already bound".
//
// Reusing a bound variable as an endpoint of a relationship in CREATE
// is legal, provided no new labels or properties are declared on that
// node — that is how CREATE attaches new relationships to existing
// nodes.
func (a *analyser) checkCreateNoRebind(pat *ast.Pattern) {
	if pat == nil {
		return
	}
	seen := map[string]struct{}{}
	for _, pp := range pat.Paths {
		// A path is "standalone-node" when its head has no Next link —
		// i.e. the entire path is just a single node with no relationship.
		standalone := pp.Head != nil && pp.Head.Next == nil && pp.Head.Node != nil
		el := pp.Head
		for el != nil {
			if np := el.Node; np != nil && np.Variable != nil {
				name := *np.Variable
				_, alreadyInScope := a.scope.Lookup(name)
				_, alreadyInPattern := seen[name]
				bound := alreadyInScope || alreadyInPattern
				hasNewAttrs := len(np.Labels) > 0 || np.Properties != nil
				if bound && (hasNewAttrs || standalone) {
					a.error(variableAlreadyBoundError(name, np.Pos))
				}
				seen[name] = struct{}{}
			}
			el = el.Next
		}
	}
}

func (a *analyser) mergeClause(m *ast.Merge) {
	// MERGE follows the same bound-node-augmentation rule as CREATE: a
	// standalone bound node in the MERGE pattern is illegal (openCypher 9
	// §3.5.2 forbids MERGE on a variable that is already bound).
	a.checkMergeNoRebind(m.Pattern)
	// MERGE relationship-type rule: similar to CREATE but undirected
	// relationships are allowed (MERGE matches either direction, and
	// creates outgoing when no match exists).
	a.checkPathPatternRelTypes(m.Pattern, false)
	a.checkCreationOrder([]*ast.PathPattern{m.Pattern})
	// MERGE may introduce new variables or reuse existing nodes.
	a.pathPatternIntroduce(m.Pattern)
	a.checkPathPatternParameterProps(m.Pattern)
	a.checkPathNonEmptyRelTypesAndLabels(m.Pattern)
	// ON CREATE / ON MATCH SET items reference existing variables.
	for _, si := range m.OnCreate {
		a.checkSetItem(si)
	}
	for _, si := range m.OnMatch {
		a.checkSetItem(si)
	}
}

func (a *analyser) setClause(s *ast.Set) {
	for _, item := range s.Items {
		a.checkSetItem(item)
	}
}

// checkSetItem validates one SET assignment beyond plain scope analysis:
//   - For a label form (`SET n:Label`) the receiver must be a node, never a
//     relationship (relationships have no labels).
//   - For a whole-entity form (`SET n = …` / `SET n += …`) a statically-known
//     non-null, non-map literal right-hand side is a TypeError.
//
// Shared by [setClause] and the MERGE ON CREATE / ON MATCH actions.
func (a *analyser) checkSetItem(item *ast.SetItem) {
	a.checkExpr(item.Target)
	if item.Value != nil {
		a.checkExpr(item.Value)
	}
	if len(item.Labels) > 0 {
		a.checkLabelTargetIsNode(item.Target, item.Pos)
		a.checkNonEmptyLabelNames(item.Labels, item.Pos)
		return
	}
	// Whole-entity assignment is identified by a Variable target (the
	// single-property form has a *ast.Property target and is value-checked at
	// runtime via InvalidPropertyType).
	if _, isVar := item.Target.(*ast.Variable); isVar {
		a.checkWholeEntitySetRHS(item.Value)
	}
}

func (a *analyser) removeClause(r *ast.Remove) {
	for _, item := range r.Items {
		a.checkExpr(item.Target)
		if len(item.Labels) > 0 {
			a.checkLabelTargetIsNode(item.Target, item.Pos)
			a.checkNonEmptyLabelNames(item.Labels, item.Pos)
		}
	}
}

// checkLabelTargetIsNode reports a TypeError when a SET/REMOVE label item
// targets a relationship variable. Labels are a node-only concept in the
// openCypher data model; Neo4j reports "Type mismatch: expected Node but was
// Relationship". Only a definitively relationship-typed variable is flagged;
// variables of unknown static type are left for runtime to avoid false
// positives.
func (a *analyser) checkLabelTargetIsNode(target ast.Expression, pos ast.Position) {
	v, ok := target.(*ast.Variable)
	if !ok {
		return
	}
	sym, ok := a.scope.Lookup(v.Name)
	if !ok {
		return // undefined variable: reported separately by checkExpr
	}
	if isRelKind(sym.Type) {
		a.error(labelOnNonNodeError(v.Name, "Relationship", pos))
	}
}

// checkWholeEntitySetRHS reports a TypeError when the right-hand side of a
// whole-entity SET (`SET n = …` / `SET n += …`) is a statically-known
// non-null, non-map literal. A null literal is legal (it clears the property
// set for `=`, no-ops for `+=`); a map literal is legal; variables (entity
// copy) and parameters are deferred to runtime.
func (a *analyser) checkWholeEntitySetRHS(value ast.Expression) {
	var got string
	switch value.(type) {
	case *ast.IntLiteral:
		got = "Integer"
	case *ast.FloatLiteral:
		got = "Float"
	case *ast.StringLiteral:
		got = "String"
	case *ast.BoolLiteral:
		got = "Boolean"
	case *ast.ListLiteral:
		got = "List"
	default:
		return
	}
	a.error(invalidSetEntityRHSError(got, positionOf(value)))
}

func (a *analyser) deleteClause(d *ast.Delete) {
	for _, e := range d.Expressions {
		a.checkExpr(e)
		a.checkDeleteExpr(e)
	}
}

func (a *analyser) detachDeleteClause(d *ast.DetachDelete) {
	for _, e := range d.Expressions {
		a.checkExpr(e)
		a.checkDeleteExpr(e)
	}
}

// foreachClause analyses FOREACH (v IN list | body). The list is read before v is bound.
// The body sees the variables of the query and v, which hides one of the same name; v
// and what the body binds end with it (rmp #3887).
func (a *analyser) foreachClause(f *ast.Foreach) {
	a.checkExpr(f.Expr)
	typ := a.elementType(f.Expr)
	saved := a.scope
	a.scope = saved.Child()
	a.scope.redefine(f.Var, f.Pos, typ)
	for _, c := range f.Body {
		a.dispatchClause(c)
	}
	a.scope = saved
}

// checkDeleteExpr verifies that a DELETE / DETACH DELETE expression is a
// node, relationship, or path. Direct non-graph literals and arithmetic
// expressions raise InvalidArgumentType at compile time. Variable
// receivers are not type-narrowed at this point (their static type may
// be "any") to avoid false positives on graph variables that came from
// a function call or other dynamic source.
func (a *analyser) checkDeleteExpr(e ast.Expression) {
	switch e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.ListLiteral, *ast.MapLiteral,
		*ast.BinaryOp, *ast.UnaryOp, *ast.LabelPredicate:
		// LabelPredicate captures the `n:Foo` shape — `DELETE n:Foo` is
		// asking the engine to delete a label, which is not a valid
		// DELETE target. The proper form is `REMOVE n:Foo`.
		a.error(invalidBooleanOperandError("DELETE", "non-graph", positionOf(e)))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Return clause
// ─────────────────────────────────────────────────────────────────────────────

func (a *analyser) returnClause(r *ast.Return) {
	a.projectionCheck(r.Projection)
}

// ─────────────────────────────────────────────────────────────────────────────
// WHERE
// ─────────────────────────────────────────────────────────────────────────────

func (a *analyser) whereClause(w *ast.Where) {
	// openCypher 9 §3.4.5: aggregations are forbidden in WHERE because
	// the filter applies per row, before any grouping; allowing
	// count/sum/… here would be ambiguous (the aggregator has no group
	// to fold over).
	if containsAggregation(w.Predicate) {
		a.error(aggregationInWhereError(positionOf(w.Predicate)))
	}
	// A bare Variable predicate must reference a Boolean-compatible value.
	// When the scope-symbol type proves the reference is a node,
	// relationship, or path the predicate cannot coerce to Boolean and
	// openCypher requires InvalidArgumentType at compile time
	// (Pattern1 [11] `WHERE (n)` where n is bound to a node).
	if v, ok := w.Predicate.(*ast.Variable); ok {
		if sym, ok := a.scope.Lookup(v.Name); ok {
			switch typ := sym.Type; typ {
			case "node", "relationship", relListType, "path":
				if typ == relListType {
					typ = "relationship"
				}
				a.error(invalidBooleanOperandError("WHERE", typ+"-variable", v.Pos))
			}
		}
	}
	a.checkExpr(w.Predicate)
}

// ─────────────────────────────────────────────────────────────────────────────
// Pattern introduction helpers
// ─────────────────────────────────────────────────────────────────────────────

// patternIntroduce walks all path patterns of one clause and introduces any
// named variables into the current scope.
//
// The relationship-uniqueness set is allocated HERE, once for the whole clause,
// and threaded through every comma-separated path pattern. That scope is the
// point: openCypher's relationship-uniqueness constraint is scoped to the
// clause, not to one path pattern, so
//
//	MATCH (a)-[r]->(b), (b)-[r]->(a)
//
// must be rejected exactly as the single-pattern form
// `MATCH (a)-[r]->()-[r]->(a)` already is. Before rmp #2528's sibling was
// filed as #2252 the set lived inside [analyser.pathPatternIntroduce], so a
// variable reused in a SIBLING comma pattern escaped the check and the query
// was silently accepted — while the RUNTIME honoured the clause scope all
// along (cypher/ir/match.go resets SiblingRelVars per clause and seeds it from
// the preceding comma patterns). The analyser now mirrors the boundary the IR
// already uses rather than inventing a second notion of scope.
//
// The boundary is the clause and nothing wider: reuse across clauses stays
// legal (`MATCH (a1)-[r:T]->() WITH r, a1 MATCH (a1)-[r:T]->(b2)` returns a
// row, pinned by TCK Match3 scenario [24]), which falls out of allocating the
// set per patternIntroduce call.
func (a *analyser) patternIntroduce(pat *ast.Pattern) {
	if pat == nil {
		return
	}
	relSeen := make(map[string]bool)
	for _, pp := range pat.Paths {
		a.pathPatternIntroduceSeen(pp, relSeen)
	}
	for _, pp := range pat.Paths {
		a.checkPathPropertyExprs(pp)
	}
}

// pathPatternIntroduce introduces one path pattern's variables with a
// relationship-uniqueness scope of its own. It is the entry point for the
// constructs that carry a SINGLE path pattern — MERGE and a pattern
// comprehension — where per-pattern and per-clause scope coincide.
func (a *analyser) pathPatternIntroduce(pp *ast.PathPattern) {
	a.pathPatternIntroduceSeen(pp, make(map[string]bool))
	a.checkPathPropertyExprs(pp)
}

// pathPatternIntroduceSeen is pathPatternIntroduce over a CALLER-OWNED
// relationship-uniqueness set, so a clause can share one set across its
// comma-separated patterns. relSeen must not be nil.
func (a *analyser) pathPatternIntroduceSeen(pp *ast.PathPattern, relSeen map[string]bool) {
	if pp == nil {
		return
	}
	// Validate a shortestPath()/allShortestPaths() wrapper before the ordinary
	// scoping pass (rmp #1691). The check is structural; the variables it
	// introduces (path, relationship-list) are still bound by the code below.
	if pp.Shortest != ast.ShortestNone {
		a.checkShortestPath(pp, relSeen)
	}
	// relSeen tracks named relationship variables already introduced in
	// this uniqueness scope — this path pattern, or the whole clause when
	// the caller owns the set. openCypher 9 §3.3.1.2 forbids re-using the
	// same relationship name; we report it here so the error surfaces
	// before type-conflict checks in relPatternIntroduce.
	el := pp.Head
	for el != nil {
		if el.Node != nil {
			a.nodePatternIntroduce(el.Node)
		}
		if el.Relationship != nil {
			if rv := el.Relationship.Variable; rv != nil {
				if relSeen[*rv] {
					a.error(relationshipUniquenessError(*rv, el.Relationship.Pos))
				}
				relSeen[*rv] = true
			}
			a.relPatternIntroduce(el.Relationship)
		}
		el = el.Next
	}
	// Path variable (p = (a)-[r]->(b)) — introduced after the path's elements, as it
	// is always new: whatever the name is bound to, an element of the path included,
	// the TCK's detail is VariableAlreadyBound (Match6 [21] to [25]).
	if pp.Variable != nil {
		name := *pp.Variable
		if a.isBound(name) {
			a.error(variableAlreadyBoundError(name, pp.Pos))
		} else {
			a.define(name, pp.Pos, "path")
		}
	}
}

// checkShortestPath enforces the openCypher 9 structural rules for a
// shortestPath() / allShortestPaths() binding (rmp #1691):
//
//   - The binding must be named (`p = shortestPath(...)`). The grammar
//     has the unnamed one too; it is rejected here.
//   - The inner pattern must be exactly one relationship between two node
//     patterns (`(a)-[*]-(b)`); a chained multi-segment inner pattern is
//     rejected.
//   - When the inner relationship is variable-length, its minimal length must
//     be 0 or 1 (`[*2..5]` is rejected). An omitted lower bound (default 1) and
//     an explicit 0 or 1 are accepted.
//   - The relationship variable is new, as in Neo4j: the search finds the
//     list, it does not match one that is given (rmp #4113).
func (a *analyser) checkShortestPath(pp *ast.PathPattern, relSeen map[string]bool) {
	if pp.Variable == nil {
		a.error(invalidShortestPathError(
			"shortestPath requires a named path binding (p = shortestPath(...))", pp.Pos))
		return
	}
	head := pp.Head
	// Inner pattern must be node-rel-node with no further segments.
	if head == nil || head.Node == nil || head.Next == nil ||
		head.Next.Relationship == nil || head.Next.Node == nil {
		a.error(invalidShortestPathError(
			"shortestPath requires a single relationship between two nodes", pp.Pos))
		return
	}
	if head.Next.Next != nil {
		a.error(invalidShortestPathError(
			"shortestPath does not support multi-segment patterns; use a single relationship between two nodes", pp.Pos))
		return
	}
	rp := head.Next.Relationship
	if rp.Range != nil && rp.Range.Min != nil {
		if m := *rp.Range.Min; m != 0 && m != 1 {
			a.error(invalidShortestPathError(
				"shortestPath does not support a minimal length different from 0 or 1", rp.Pos))
		}
	}
	if rp.Variable != nil && !relSeen[*rp.Variable] { // the caller reports a name of this clause
		if sym, bound := a.scope.Lookup(*rp.Variable); bound && !relVarConflicts(sym.Type, rp) {
			a.error(variableAlreadyBoundError(*rp.Variable, rp.Pos))
		}
	}
}

func (a *analyser) nodePatternIntroduce(np *ast.NodePattern) {
	if np.Variable == nil {
		return
	}
	name := *np.Variable
	// If already defined, it is a re-use (bound node) — provided the
	// existing binding is also a node. Re-using a relationship or path
	// variable as a node is a VariableTypeConflict.
	if sym, ok := a.scope.Lookup(name); ok {
		if conflictsWith(sym.Type, "node") {
			a.error(redeclarationError(name, np.Pos))
		}
		return
	}
	a.define(name, np.Pos, "node")
}

// validateRelRange flags negative lower or upper bounds on a variable-length
// relationship pattern (`-[r:T*-2..3]->`). Both bounds must be non-negative
// per openCypher 9 §3.2.6, and Min must not exceed Max when both are
// present. Reports the violation as InvalidRelationshipPattern.
func (a *analyser) validateRelRange(rp *ast.RelationshipPattern) {
	if rp == nil || rp.Range == nil {
		return
	}
	if rp.Range.Min != nil && *rp.Range.Min < 0 {
		a.error(invalidBooleanOperandError("range", "negative-lower-bound", rp.Pos))
	}
	if rp.Range.Max != nil && *rp.Range.Max < 0 {
		a.error(invalidBooleanOperandError("range", "negative-upper-bound", rp.Pos))
	}
	// Min > Max is a real-but-rare authoring mistake; we intentionally do
	// NOT flag it here because the parser's normalize-then-abs pipeline
	// (see cypher/parser/normalize.go) collapses originally-negative range
	// bounds back to positive numbers, so a user-written `*-2..1` reaches
	// sema as `*2..1` and would trip a false positive. A separate parser-
	// level fix that preserves the originally-negative sign is required
	// before this check can be re-enabled.
}

func (a *analyser) relPatternIntroduce(rp *ast.RelationshipPattern) {
	a.validateRelRange(rp)
	if rp.Variable == nil {
		return
	}
	name := *rp.Variable
	// Re-using an existing name as a relationship: must be a relationship
	// already, otherwise VariableTypeConflict. Exception: a variable-length
	// relationship pattern (`[rs*]`) accepts a previously-bound "value" or
	// "list" alias as a list-of-relationships constraint — openCypher
	// allows `WITH [r1, r2] AS rs MATCH (a)-[rs*]->(b)` so the var-length
	// match is restricted to the supplied relationship list.
	if sym, ok := a.scope.Lookup(name); ok {
		if relVarConflicts(sym.Type, rp) {
			a.error(redeclarationError(name, rp.Pos))
		}
		return
	}
	a.define(name, rp.Pos, relVarType(rp))
}

// relListType is the static type of a variable bound by a variable-length
// relationship pattern (`[rs*]`): a List of relationships, not a relationship
// (openCypher 9, "Variable-length pattern matching" — the variable is bound to
// the list of relationships of the matched path; clauses/match/Match4.feature).
// It is interchangeable with "relationship" in every check that predates it
// (see [isRelKind]); only a check that must tell a list from a single
// relationship reads it distinctly — [analyser.checkFunctionArgTypes] admits it
// for size(), which is defined on lists (rmp #2912).
const relListType = "relationship-list"

// relVarType returns the static type a relationship pattern binds its variable
// to: [relListType] for a variable-length pattern, "relationship" otherwise.
func relVarType(rp *ast.RelationshipPattern) string {
	if rp.Range != nil {
		return relListType
	}
	return "relationship"
}

// isRelKind reports whether typ is "relationship" or [relListType].
func isRelKind(typ string) bool {
	return typ == "relationship" || typ == relListType
}

// pathPatternRefCheck walks a path pattern in pure-reference mode: every
// named node and relationship variable must already be in scope, otherwise
// KindUndefinedVar is reported. Used for bare WHERE pattern predicates
// (existential checks) where openCypher forbids variable introduction.
//
// A variable that is in scope must also be usable in the position it fills,
// exactly as [analyser.nodePatternIntroduce] and [analyser.relPatternIntroduce]
// require of MATCH and of a pattern comprehension: a name statically known to
// hold something else raises VariableTypeConflict (clauses/match/Match2.feature
// [13] for a relationship variable bound to a value, Match1.feature [11] for a
// node variable). Without this, `WITH 123 AS r MATCH (a), (b) WHERE
// (a)-[r]->(b)` compiled and answered false while the comprehension over the same
// pattern was rejected (rmp #2911). A name whose static type is unknown ("any"),
// such as NULL or a parameter, is left to the runtime, as MATCH leaves it.
func (a *analyser) pathPatternRefCheck(pp *ast.PathPattern) {
	if pp == nil {
		return
	}
	if pp.Variable != nil {
		if _, ok := a.scope.Lookup(*pp.Variable); !ok {
			a.error(undefinedVarError(*pp.Variable, pp.Pos))
		}
	}
	for el := pp.Head; el != nil; el = el.Next {
		if np := el.Node; np != nil && np.Variable != nil {
			sym, ok := a.scope.Lookup(*np.Variable)
			switch {
			case !ok:
				a.error(undefinedVarError(*np.Variable, np.Pos))
			case conflictsWith(sym.Type, "node"):
				a.error(redeclarationError(*np.Variable, np.Pos))
			}
		}
		if rp := el.Relationship; rp != nil && rp.Variable != nil {
			sym, ok := a.scope.Lookup(*rp.Variable)
			switch {
			case !ok:
				a.error(undefinedVarError(*rp.Variable, rp.Pos))
			case relVarConflicts(sym.Type, rp):
				a.error(redeclarationError(*rp.Variable, rp.Pos))
			}
		}
	}
}

// relVarConflicts reports whether a variable of static type have cannot fill the
// relationship pattern rp. A variable-length pattern (`[rs*]`) also accepts a
// "value" or "list" binding, the relationship list it is constrained to (`WITH
// [r1, r2] AS rs MATCH (a)-[rs*]->(b)`).
func relVarConflicts(have string, rp *ast.RelationshipPattern) bool {
	if rp.Range != nil && (have == "value" || have == "list") {
		return false
	}
	return conflictsWith(have, "relationship")
}

// conflictsWith reports whether an existing symbol of kind have can be
// safely bound a second time as kind want. "any" tolerates either side
// (used for projection aliases and YIELD items where the static type is
// unknown). Identical kinds never conflict.
func conflictsWith(have, want string) bool {
	if isRelKind(have) && isRelKind(want) {
		return false
	}
	if have == want || have == "" || have == "any" || want == "any" {
		return false
	}
	return true
}

// ─────────────────────────────────────────────────────────────────────────────
// Projection check (RETURN / WITH source-expression validation)
// ─────────────────────────────────────────────────────────────────────────────

// projectionCheck validates that all expressions in a RETURN projection
// reference only variables that are in scope.
//
// ORDER BY, SKIP, and LIMIT see the projected aliases in addition to every
// pre-projection binding, so the alias names are introduced into the
// current scope before those clauses are validated. The scope mutation
// stays local to projectionCheck — it does not leak to subsequent clauses
// because RETURN is the terminal clause of a single query.
func (a *analyser) projectionCheck(proj *ast.Projection) {
	if proj.All {
		// RETURN * requires at least one in-scope variable, walking
		// through parent scopes (a subquery RETURN * still sees outer
		// bindings via the parent chain). openCypher 9 §3.3.2 rejects
		// star projection with a truly empty scope as
		// NoVariablesInScope.
		if !scopeHasAnyName(a.scope) && len(proj.Items) == 0 {
			a.error(noVariablesInScopeError(proj.Pos))
		}
		proj = a.expandStar(proj)
	}
	a.returned = a.returnedVars(proj)
	a.columns = a.columnNames(proj)
	// Reject duplicate output column names (e.g. RETURN 1 AS a, 2 AS a).
	// openCypher 9 §3.3.3 raises ColumnNameConflict at compile time for
	// any projection whose output column list is not unique.
	seenCols := map[string]struct{}{}
	for _, item := range proj.Items {
		name := projectedName(item.Expr, item.Alias)
		if name == "" {
			continue
		}
		if _, dup := seenCols[name]; dup {
			a.error(columnNameConflictError(name, item.Pos))
		}
		seenCols[name] = struct{}{}
	}
	for _, item := range proj.Items {
		// openCypher rejects non-deterministic function calls (rand,
		// randomUUID) inside an aggregation argument because their value
		// changes per call, leaving the aggregation result undefined.
		// Surfaces as SyntaxError(NonConstantExpression) per Return6 [15].
		if pos, ok := nondetInsideAggArg(item.Expr); ok {
			a.error(invalidBooleanOperandError("aggregation-argument", "non-constant", pos))
		}
		a.checkProjected(item.Expr)
	}
	a.checkAmbiguousAggregation(proj)
	a.checkNestedAggregation(proj)
	// Introduce projected aliases (and bare-Variable projections) so that
	// ORDER BY / SKIP / LIMIT references resolve. Redeclaration errors are
	// suppressed here because the alias often shadows a pre-existing name
	// (e.g. `RETURN n.id AS n`).
	types := make([]string, len(proj.Items))
	for i, item := range proj.Items {
		types[i] = a.inferProjectedType(item.Expr)
	}
	for i, item := range proj.Items {
		a.introduceAlias(item.Expr, item.Alias, item.Pos, types[i])
	}
	if len(proj.OrderBy) > 0 && !proj.All && collapsesRows(proj) {
		a.checkOrderByAfterCollapse(proj, a.returned)
	} else { // a `*` projects every variable
		for _, s := range proj.OrderBy {
			a.checkProjected(s.Expr)
		}
	}
	a.checkOrderByAggregation(proj)
	a.checkProjectionSkipLimit("SKIP", proj.Skip)
	a.checkProjectionSkipLimit("LIMIT", proj.Limit)
}

// checkProjectionSkipLimit validates the SKIP and LIMIT expressions of
// a projection at compile time. It composes three checks:
//   - generic checkExpr (variable scoping, sub-expression types);
//   - non-constant expressions referencing variables (openCypher 9 §3.6
//     requires SKIP/LIMIT to be constant);
//   - literal-type rules: negative IntLiteral → NegativeIntegerArgument;
//     FloatLiteral → InvalidArgumentType.
//
// Parameters ($x) are deliberately accepted at compile time; they are
// validated at runtime when their values are known.
func (a *analyser) checkProjectionSkipLimit(clause string, e ast.Expression) {
	if e == nil {
		return
	}
	errsBefore := len(a.errs)
	a.checkExpr(e)
	if len(a.errs) == errsBefore && hasVariableReference(e) {
		a.error(invalidBooleanOperandError(clause, "non-constant", positionOf(e)))
	}
	switch v := e.(type) {
	case *ast.IntLiteral:
		if v.Value < 0 {
			a.error(negativeIntegerArgumentError(clause, v.Value, v.Pos))
		}
	case *ast.FloatLiteral:
		a.error(invalidIntegerArgumentError(clause, "FLOAT", v.Pos))
	}
}

// hasVariableReference reports whether e (or any sub-expression) refers
// to a variable. Used to detect non-constant SKIP / LIMIT expressions
// per openCypher: both clauses must be constant at compile time.
// Parameters ($x) are NOT considered variable references — they bind at
// query-parameter time, before execution, and openCypher classifies
// them as constants for SKIP/LIMIT purposes.
func hasVariableReference(e ast.Expression) bool {
	if e == nil {
		return false
	}
	switch v := e.(type) {
	case *ast.Variable:
		return true
	case *ast.Property:
		return true
	case *ast.BinaryOp:
		return hasVariableReference(v.Left) || hasVariableReference(v.Right)
	case *ast.UnaryOp:
		return hasVariableReference(v.Operand)
	case *ast.FunctionInvocation:
		for _, a := range v.Args {
			if hasVariableReference(a) {
				return true
			}
		}
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if hasVariableReference(el) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, val := range v.Values {
			if hasVariableReference(val) {
				return true
			}
		}
	}
	return false
}

// checkProjected analyses e, an item or a sort key of a RETURN or WITH: the only places
// where an aggregate function may stand.
func (a *analyser) checkProjected(e ast.Expression) {
	a.aggregates = true
	a.checkExpr(e)
	a.aggregates = false
}

// checkPerRow analyses expressions that stand inside e of [analyser.checkProjected] and
// are evaluated for each element of a list or each match of a pattern: they have no group
// to aggregate over.
func (a *analyser) checkPerRow(parts ...ast.Expression) {
	saved := a.aggregates
	a.aggregates = false
	for _, part := range parts {
		a.checkExpr(part)
	}
	a.aggregates = saved
}

// ─────────────────────────────────────────────────────────────────────────────
// Expression checker
// ─────────────────────────────────────────────────────────────────────────────

// checkExpr recursively validates that every Variable reference in e resolves
// to a symbol in the current scope chain.
//
//nolint:gocyclo // One branch per concrete Expression type; complexity is structural.
func (a *analyser) checkExpr(e ast.Expression) {
	if e == nil {
		return
	}
	if a.projected != nil {
		if _, ok := a.projected[e.String()]; ok {
			return
		}
	}
	switch v := e.(type) {
	case *ast.Variable:
		if _, ok := a.scope.Lookup(v.Name); !ok {
			a.error(undefinedVarError(v.Name, v.Pos))
		}

	case *ast.Property:
		if a.grouped != nil {
			if _, ok := a.grouped[v.String()]; ok {
				return
			}
		}
		a.checkExpr(v.Receiver)
		// Compile-time type check: property access on a direct
		// StringLiteral / ListLiteral / BoolLiteral receiver is
		// statically invalid (`RETURN 'str'.foo`, `RETURN [].foo`,
		// `RETURN true.foo`). MapLiteral is excluded because maps DO
		// admit property access (`RETURN {k: 1}.k`).
		//
		// IntLiteral and FloatLiteral receivers: the parser reconstructs
		// float literals like `1.0` from an IntLiteral atom followed by a
		// single all-digit "Name" accessor (visitPropertyExpression T937).
		// When that reconstruction fires the visitor emits a *ast.FloatLiteral
		// — not a *ast.Property — so a *ast.Property node whose receiver is
		// *ast.IntLiteral or *ast.FloatLiteral that reaches sema CANNOT be a
		// float literal reconstruction. Any such node is a genuine property
		// access on a numeric literal (e.g. `RETURN (5).foo` or `RETURN 5.foo`
		// where `foo` is a non-digit identifier), which is a type error (#1430).
		switch v.Receiver.(type) {
		case *ast.StringLiteral, *ast.ListLiteral, *ast.BoolLiteral,
			*ast.IntLiteral, *ast.FloatLiteral:
			a.error(propertyAccessError(v.Pos))
		}
		// Transitive check: when the receiver is a Variable whose
		// scope symbol carries a static type that cannot have
		// properties (scalar / list / path), reject the access at
		// compile time. Path variables (`p = (a)-[*]->(b)`) carry the
		// path itself, not a map; openCypher requires `p.prop` to
		// raise a SyntaxError, InvalidArgumentType, at compile time
		// (MatchWhere1 [14]), and a TypeError of that detail for a
		// value (Graph6 [9], Map1 [6]). Map / node / relationship / any all admit property
		// access (or might at runtime, for "any"), so they pass
		// through.
		if vref, isVar := v.Receiver.(*ast.Variable); isVar {
			if sym, ok := a.scope.Lookup(vref.Name); ok {
				switch sym.Type {
				case "scalar", "list":
					a.error(propertyAccessError(v.Pos))
				case "path":
					a.error(invalidBooleanOperandError(".", "non-graph", v.Pos))
				}
			}
		}

	case *ast.LabelPredicate:
		a.checkExpr(v.Receiver)
		// A label-predicate expression (WHERE n:Label, RETURN n:Label) must
		// also carry non-empty label names, for policy consistency with the
		// pattern sites (#1878). An empty label here is benign (it evaluates to
		// false rather than matching everything), but openCypher has no empty
		// label, so reject it uniformly.
		a.checkNonEmptyLabelNames(v.Labels, v.Pos)

	case *ast.BinaryOp:
		a.exprDepth++
		if a.exprDepth > maxExprDepth {
			a.exprDepth--
			a.error(tooDeepExprError(v.Pos))
			return
		}
		if isLogicalOperator(v.Operator) {
			if kind, bad := nonBooleanLiteralKind(v.Left); bad {
				a.error(invalidBooleanOperandError(v.Operator, kind, v.Pos))
			}
			if kind, bad := nonBooleanLiteralKind(v.Right); bad {
				a.error(invalidBooleanOperandError(v.Operator, kind, v.Pos))
			}
		}
		// The IN operator requires a List on the right; a literal of any
		// other type is a static type error per openCypher.
		if strings.EqualFold(v.Operator, "IN") {
			if kind, bad := nonListLiteralKind(v.Right); bad {
				a.error(invalidBooleanOperandError(v.Operator, kind, v.Pos))
			}
		}
		a.checkExpr(v.Left)
		a.checkExpr(v.Right)
		a.exprDepth--

	case *ast.UnaryOp:
		a.exprDepth++
		if a.exprDepth > maxExprDepth {
			a.exprDepth--
			a.error(tooDeepExprError(v.Pos))
			return
		}
		if isLogicalOperator(v.Operator) {
			if kind, bad := nonBooleanLiteralKind(v.Operand); bad {
				a.error(invalidBooleanOperandError(v.Operator, kind, v.Pos))
			}
		}
		a.checkExpr(v.Operand)
		a.exprDepth--

	case *ast.FunctionInvocation:
		qualified := v.Name
		if len(v.Namespace) > 0 {
			qualified = strings.Join(append(append([]string{}, v.Namespace...), v.Name), ".")
		}
		if !a.isKnownFunctionName(strings.ToLower(qualified)) {
			a.error(unknownFunctionError(qualified, v.Pos))
		}
		switch _, isAgg := extractAggregation(v); {
		case isAgg && !a.aggregates:
			// TCK List12 [7], Call1 [16], MatchWhere1 [15]; Neo4j 5.26 for the clauses
			// the TCK does not cover.
			a.error(misplacedAggregationError(v.Name, v.Pos))
		case isAgg && a.projected != nil:
			// The groups are gone: only an aggregate the clause projects has a value
			// (openCypher 9, ORDER BY).
			a.error(invalidAggregationError(v.Pos))
		}
		a.checkFunctionArgTypes(v)
		// Quantifier predicate type check: `any/none/all/single(x IN
		// homogeneous-literal-list WHERE …)` must use the bound variable
		// in operations compatible with the inferred element type.
		// Arithmetic on a String / Boolean / Null list element is the
		// canonical openCypher TCK InvalidArgumentType (Quantifier1-4).
		if v.Quantifier && len(v.Args) == 1 {
			if lc, ok := v.Args[0].(*ast.ListComprehension); ok && lc != nil {
				a.checkQuantifierPredicateTypes(lc, v.Pos)
			}
		}
		for _, arg := range v.Args {
			a.checkExpr(arg)
		}

	case *ast.CaseExpression:
		a.checkExpr(v.Subject)
		for _, alt := range v.Alternatives {
			a.checkExpr(alt.Condition)
			a.checkExpr(alt.Consequent)
		}
		a.checkExpr(v.ElseExpr)

	case *ast.ListLiteral:
		for _, elem := range v.Elements {
			a.checkExpr(elem)
		}

	case *ast.MapLiteral:
		for _, val := range v.Values {
			a.checkExpr(val)
		}

	case *ast.SubscriptExpr:
		a.checkExpr(v.Expr)
		a.checkExpr(v.Index)

	case *ast.SliceExpr:
		a.checkExpr(v.Expr)
		a.checkExpr(v.From)
		a.checkExpr(v.To)

	case *ast.ReduceExpr:
		// Source and init are evaluated in the outer scope. The source must
		// be a List (rmp #3325).
		a.checkExpr(v.Init)
		a.checkListSource(v.Source)
		a.checkExpr(v.Source)
		elem := a.elementType(v.Source)
		// AccVar and ElemVar are local to the reduce body.
		inner := a.scope.Child()
		saved := a.scope
		a.scope = inner
		if err := a.scope.Define(v.AccVar, v.Pos, "any"); err != nil {
			a.error(err)
		}
		if err := a.scope.Define(v.ElemVar, v.Pos, elem); err != nil {
			a.error(err)
		}
		a.checkPerRow(v.Projection)
		a.scope = saved

	case *ast.ListComprehension:
		// Source is evaluated in the outer scope. It must be a List (list
		// comprehension, quantifiers, legacy reduce): a source statically
		// known not to be one is InvalidArgumentType (rmp #3325).
		a.checkListSource(v.Source)
		a.checkExpr(v.Source)
		elem := a.elementType(v.Source)
		// The loop variable is local to the comprehension.
		inner := a.scope.Child()
		saved := a.scope
		a.scope = inner
		if err := a.scope.Define(v.Variable, v.Pos, elem); err != nil {
			a.error(err)
		}
		a.checkPerRow(v.Predicate, v.Projection)
		a.scope = saved

	case *ast.PatternComprehension:
		// Pattern comprehension: optional path variable + pattern + predicate + projection.
		inner := a.scope.Child()
		saved := a.scope
		a.scope = inner
		if v.Variable != nil {
			if err := a.scope.Define(*v.Variable, v.Pos, "path"); err != nil {
				a.error(err)
			}
		}
		a.pathPatternIntroduce(v.Pattern)
		a.checkPathNonEmptyRelTypesAndLabels(v.Pattern)
		a.checkPerRow(v.Predicate, v.Projection)
		a.scope = saved

	case *ast.MapProjection:
		a.checkExpr(v.Subject)
		for _, item := range v.Items {
			if !item.IsAll && item.Value != nil {
				a.checkExpr(item.Value)
			}
		}

	case *ast.ExistsSubquery:
		a.existsSubquery(v)

	case *ast.CountSubquery:
		a.countSubquery(v)

	case *ast.CollectSubquery:
		// Analysed exactly as the block form of EXISTS and COUNT: outer
		// variables are visible, inner ones do not leak (rmp #2047).
		a.subqueryBranches(v.Query)

	case *ast.PathPattern:
		// A shortestPath()/allShortestPaths() wrapper in expression context
		// (WHERE / RETURN / EXISTS{} / COUNT{}) is not supported: it is
		// rejected with a clear message rather than mis-evaluated (rmp #1691).
		if v.Shortest != ast.ShortestNone {
			a.error(invalidShortestPathError(
				"shortestPath is only supported as a named path binding in MATCH / OPTIONAL MATCH", v.Pos))
			return
		}
		// PathPattern in expression context (a bare pattern predicate in
		// WHERE, e.g. `WHERE (a)-[r]->(b)`). Per openCypher, a bare
		// pattern predicate may NOT introduce new variables — every node
		// and relationship variable must already be in scope. We only
		// check references; we never call Define.
		a.pathPatternRefCheck(v)
		a.checkPathPropertyExprs(v)
		a.checkPathNonEmptyRelTypesAndLabels(v)
		// A bare node pattern such as `WHERE (n)` is not a valid
		// predicate — openCypher requires at least one relationship in
		// an expression-position path pattern (existential check). Flag
		// it as InvalidArgumentType so Pattern1 [11] surfaces the
		// canonical compile-time error.
		if v.Head != nil && v.Head.Next == nil && v.Head.Relationship == nil {
			a.error(invalidBooleanOperandError("WHERE", "bare-node-pattern", v.Pos))
		}

	// Literals and parameters carry no variable references.
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		// nothing

	// OverflowIntLit should have been consumed by the parser's
	// visitPropertyExpression before reaching sema. If one escapes,
	// emit an IntegerOverflow error as a defence-in-depth measure.
	case *ast.OverflowIntLit:
		a.error(&ScopeError{
			Kind:    KindInvalidArgumentType,
			Pos:     v.Pos,
			Message: "integer literal out of range: " + v.Text,
		})

	default:
		// Unknown expression type — no action; do not panic.
	}
}

// existsSubquery analyses an EXISTS { … } expression.  The subquery sees all
// outer-scope variables but may not leak its own variables outwards.
func (a *analyser) existsSubquery(e *ast.ExistsSubquery) {
	if e.Call { // exists(pattern) introduces no variable
		for _, pp := range e.Pattern.Paths {
			a.pathPatternRefCheck(pp)
		}
	}
	sub := a.subquery()
	if e.Pattern != nil {
		sub.patternIntroduce(e.Pattern)
		sub.checkNonEmptyRelTypesAndLabels(e.Pattern)
		// Validate any inline WHERE clause that the parser preserved on
		// the pattern form (e.g. `EXISTS { (n)-->(m) WHERE n.prop = m.prop }`).
		// The predicate runs in the same scope as the pattern; aggregations
		// are forbidden here per openCypher 9 §3.4.5.
		if e.Where != nil {
			sub.whereClause(e.Where)
		}
		a.errs = append(a.errs, sub.errs...)
		return
	}
	a.subqueryBranches(e.Query)
}

// subqueryBranches analyses the block-form body of an EXISTS or COUNT
// subquery. Each branch of a UNION body is analysed in a scope of its own that
// sees every outer-scope variable and shares nothing with its sibling branches,
// exactly as a top-level UNION's branches share nothing ([analyser.multiQuery]).
// Neo4j analyses a subquery UNION the same way: Union.checkRecursively wraps
// each branch in withScopedState after importValuesFromScope(outer)
// (github.com/neo4j/neo4j 2026.07.1,
// community/cypher/front-end/ast/src/main/scala/org/neo4j/cypher/internal/ast/Query.scala:1157-1207).
func (a *analyser) subqueryBranches(q ast.Query) {
	var union unionColumns
	for _, branch := range ast.QueryBranches(q) {
		sub := a.subquery()
		sub.singleQuery(branch)
		a.errs = append(a.errs, sub.errs...)
		a.error(union.add(branch, sub))
	}
}

// countSubquery analyses a COUNT { … } expression identically to EXISTS.
func (a *analyser) countSubquery(c *ast.CountSubquery) {
	sub := a.subquery()
	if c.Pattern != nil {
		sub.patternIntroduce(c.Pattern)
		sub.checkNonEmptyRelTypesAndLabels(c.Pattern)
		if c.Where != nil {
			sub.whereClause(c.Where)
		}
		a.errs = append(a.errs, sub.errs...)
		return
	}
	a.subqueryBranches(c.Query)
}

// isLogicalOperator returns true for the openCypher logical operators whose
// operands must be Boolean (or NULL). The comparison is case-insensitive
// because the parser may surface either casing.
func isLogicalOperator(op string) bool {
	switch strings.ToUpper(op) {
	case "AND", "OR", "XOR", "NOT":
		return true
	}
	return false
}

// nonBooleanLiteralKind classifies e as a literal expression of a known
// non-boolean type. It returns (kindString, true) for IntLiteral,
// FloatLiteral, StringLiteral, ListLiteral, and MapLiteral; ("", false) for
// BoolLiteral, NullLiteral, variables, parameters, function calls, and any
// other expression whose type is not statically constrained to non-boolean.
//
// The classification is conservative: only direct literals are flagged so
// that valid dynamic expressions like `x AND y` (where x/y may be booleans
// at runtime) remain unchecked. The TCK Boolean1-4 test family asserts the
// compile-time error only for literal operands; complex expressions like
// `(1+2) AND true` are out of scope here.
func nonBooleanLiteralKind(e ast.Expression) (string, bool) {
	switch e.(type) {
	case *ast.IntLiteral:
		return "Integer", true
	case *ast.FloatLiteral:
		return "Float", true
	case *ast.StringLiteral:
		return "String", true
	case *ast.ListLiteral:
		return "List", true
	case *ast.MapLiteral:
		return "Map", true
	}
	return "", false
}

// checkListSource reports InvalidArgumentType when src, the source of a list
// comprehension, a quantifier (all/any/none/single) or reduce, is statically
// known not to be a List: a non-list literal (see [nonListLiteralKind]) or a
// variable whose scope type is a node, a relationship, a path, a scalar or a
// map. A variable-length relationship variable ([relListType]) holds a List
// and is accepted. Null, parameters and every expression of unknown type are
// left to the runtime check in cypher/expr, which raises a TypeError.
//
// openCypher has no TCK scenario for this source; the rule mirrors List5 [42]
// (a non-list right operand of IN is InvalidArgumentType at compile time) and
// Neo4j's front end (SemanticExpressionCheck.FilteringExpressions expects
// CTList(CTAny) for the source) (rmp #3325).
func (a *analyser) checkListSource(src ast.Expression) {
	if kind, bad := nonListLiteralKind(src); bad {
		a.error(nonListSourceError(kind+" literal", positionOf(src)))
		return
	}
	v, ok := src.(*ast.Variable)
	if !ok {
		return
	}
	sym, ok := a.scope.Lookup(v.Name)
	if !ok {
		return
	}
	switch sym.Type {
	case "node", "relationship", "path", "scalar", "map":
		a.error(nonListSourceError(sym.Type+" variable", v.Pos))
	}
}

// nonListLiteralKind classifies e as a literal expression of a known
// non-list type. It returns (kindString, true) for IntLiteral,
// FloatLiteral, StringLiteral, BoolLiteral, and MapLiteral. Returns
// ("", false) for ListLiteral, NullLiteral, variables, parameters,
// function calls, and any other expression whose type is not statically
// constrained to non-list.
func nonListLiteralKind(e ast.Expression) (string, bool) {
	switch e.(type) {
	case *ast.IntLiteral:
		return "Integer", true
	case *ast.FloatLiteral:
		return "Float", true
	case *ast.StringLiteral:
		return "String", true
	case *ast.BoolLiteral:
		return "Boolean", true
	case *ast.MapLiteral:
		return "Map", true
	}
	return "", false
}

// isAggregateFuncName reports whether name (case-insensitive) is one of the
// built-in aggregate functions.
func isAggregateFuncName(name string) bool {
	switch strings.ToLower(name) {
	case "count", "sum", "avg", "min", "max", "collect",
		"stdev", "stdevp", "percentilecont", "percentiledisc":
		return true
	}
	return false
}

// nestedAggPos returns the position of an aggregate function call that has an
// aggregate inside one of its arguments (e.g. count(count(*))), if any.
func nestedAggPos(e ast.Expression) (ast.Position, bool) {
	var found bool
	var pos ast.Position
	var walk func(ast.Expression)
	walk = func(x ast.Expression) {
		if x == nil || found {
			return
		}
		if fn, ok := x.(*ast.FunctionInvocation); ok && isAggregateFuncName(fn.Builtin()) {
			for _, arg := range fn.Args {
				if containsAggregation(arg) {
					found = true
					pos = positionOf(fn)
					return
				}
			}
		}
		switch v := x.(type) {
		case *ast.FunctionInvocation:
			for _, arg := range v.Args {
				walk(arg)
			}
		case *ast.BinaryOp:
			walk(v.Left)
			walk(v.Right)
		case *ast.UnaryOp:
			walk(v.Operand)
		case *ast.Property:
			walk(v.Receiver)
		case *ast.LabelPredicate:
			walk(v.Receiver)
		case *ast.SubscriptExpr:
			walk(v.Expr)
			walk(v.Index)
		case *ast.SliceExpr:
			walk(v.Expr)
			walk(v.From)
			walk(v.To)
		case *ast.CaseExpression:
			walk(v.Subject)
			for _, alt := range v.Alternatives {
				walk(alt.Condition)
				walk(alt.Consequent)
			}
			walk(v.ElseExpr)
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				walk(el)
			}
		case *ast.MapLiteral:
			for _, val := range v.Values {
				walk(val)
			}
		case *ast.MapProjection:
			walk(v.Subject)
			for _, it := range v.Items {
				if it != nil {
					walk(it.Value)
				}
			}
		case *ast.ReduceExpr:
			walk(v.Init)
			walk(v.Source)
			walk(v.Projection)
		}
	}
	walk(e)
	return pos, found
}

// checkNestedAggregation enforces openCypher's prohibition on an aggregate
// function nested inside another aggregate's argument (e.g. count(count(*))).
// The TCK expects a SyntaxError with detail NestedAggregation (Return6 [14]).
func (a *analyser) checkNestedAggregation(proj *ast.Projection) {
	if proj == nil {
		return
	}
	for _, item := range proj.Items {
		if item == nil {
			continue
		}
		if pos, ok := nestedAggPos(item.Expr); ok {
			a.error(nestedAggregationError(pos))
			return
		}
	}
	for _, s := range proj.OrderBy {
		if s == nil {
			continue
		}
		if pos, ok := nestedAggPos(s.Expr); ok {
			a.error(nestedAggregationError(pos))
			return
		}
	}
}

// checkAmbiguousAggregation enforces openCypher 9 §5.3.3: in an item or a sort key that
// aggregates, everything a variable reads OUTSIDE the aggregate calls (the `me.age` of
// `me.age + count(you.age)`) must be a grouping key of the projection; otherwise it has
// no single value in the group and the item is an AmbiguousAggregationExpression.
//
// A grouping key is a variable or a property that is an item of its own. A variable
// allows its properties; a property allows itself alone, not the variable. A compound
// item (`me.age + you.age`) allows nothing: the rule is per leaf (ReturnOrderBy6 [5]). A
// sort key may also read the aliases (ReturnOrderBy6 [2]); an item may not, as an alias
// can have the name of a variable below.
func (a *analyser) checkAmbiguousAggregation(proj *ast.Projection) {
	if proj == nil || a.grouped != nil {
		return
	}
	hasAgg := false
	keys := groupingKeys{vars: map[string]struct{}{}, props: map[string]struct{}{}}
	for _, item := range proj.Items {
		if containsAggregation(item.Expr) {
			hasAgg = true
			continue
		}
		switch n := item.Expr.(type) {
		case *ast.Variable:
			keys.vars[n.Name] = struct{}{}
		case *ast.Property:
			keys.props[n.String()] = struct{}{}
		}
	}
	if !hasAgg {
		return
	}
	check := func(e ast.Expression) {
		if !containsAggregation(e) {
			return
		}
		if pos, name, bad := keys.ungrouped(a, e); bad {
			a.error(ambiguousAggregationError(name, pos))
		}
	}
	for _, item := range proj.Items {
		check(item.Expr)
	}
	if len(proj.OrderBy) == 0 {
		return
	}
	for _, item := range proj.Items {
		if item.Alias != nil {
			keys.vars[*item.Alias] = struct{}{}
		}
	}
	for _, s := range proj.OrderBy {
		if s != nil {
			check(s.Expr)
		}
	}
}

// groupingKeys are what an expression over a group can read outside an aggregate:
// variables, and properties by their text.
type groupingKeys struct{ vars, props map[string]struct{} }

// with returns k with the variables locals of a comprehension or a reduce.
func (k groupingKeys) with(locals ...string) groupingKeys {
	k.vars = maps.Clone(k.vars)
	for _, name := range locals {
		k.vars[name] = struct{}{}
	}
	return k
}

// ungrouped returns the first variable e reads outside an aggregate that k does not
// hold, with its position. a is the analyser of the projection.
func (k groupingKeys) ungrouped(a *analyser, e ast.Expression) (pos ast.Position, name string, bad bool) {
	each := func(es ...ast.Expression) (ast.Position, string, bool) {
		for _, x := range es {
			if pos, name, bad := k.ungrouped(a, x); bad {
				return pos, name, true
			}
		}
		return ast.Position{}, "", false
	}
	switch n := e.(type) {
	case nil:
		return each()
	case *ast.Variable:
		if _, ok := k.vars[n.Name]; ok {
			return each()
		}
		return n.Pos, n.Name, true
	case *ast.Property:
		if len(k.props) > 0 {
			if _, ok := k.props[n.String()]; ok {
				return each()
			}
		}
		return each(n.Receiver)
	case *ast.LabelPredicate:
		return each(n.Receiver)
	case *ast.BinaryOp:
		return each(n.Left, n.Right)
	case *ast.UnaryOp:
		return each(n.Operand)
	case *ast.SubscriptExpr:
		return each(n.Expr, n.Index)
	case *ast.SliceExpr:
		return each(n.Expr, n.From, n.To)
	case *ast.FunctionInvocation:
		if _, ok := extractAggregation(n); ok {
			return each() // its argument is read on every row of the group
		}
		return each(n.Args...)
	case *ast.ListLiteral:
		return each(n.Elements...)
	case *ast.MapLiteral:
		return each(n.Values...)
	case *ast.CaseExpression:
		parts := []ast.Expression{n.Subject}
		for _, alt := range n.Alternatives {
			parts = append(parts, alt.Condition, alt.Consequent)
		}
		return each(append(parts, n.ElseExpr)...)
	case *ast.MapProjection:
		parts := []ast.Expression{n.Subject}
		for _, it := range n.Items {
			if it != nil {
				parts = append(parts, it.Value)
			}
		}
		return each(parts...)
	case *ast.ListComprehension:
		if pos, name, bad := each(n.Source); bad {
			return pos, name, true
		}
		k = k.with(n.Variable)
		return each(n.Predicate, n.Projection)
	case *ast.ReduceExpr:
		if pos, name, bad := each(n.Init, n.Source); bad {
			return pos, name, true
		}
		k = k.with(n.AccVar, n.ElemVar)
		return each(n.Projection)
	case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		if name := k.readsUngrouped(a, e); name != "" {
			return k.positionIn(e, name), name, true
		}
	}
	return each()
}

// readsUngrouped returns the first variable e, a pattern or a subquery, reads of the
// scope of a that k does not hold, or "". Which names of e are variables of that scope and
// which are its own is for the analysis of e to say: e is analysed again, over symbols
// that tell when they are read. Its errors are already reported.
func (k groupingKeys) readsUngrouped(a *analyser, e ast.Expression) string {
	first := ""
	read := func(name string) {
		if first == "" {
			first = name
		}
	}
	scope := newScope()
	for name := range k.vars {
		scope.redefine(name, ast.Position{}, "any")
	}
	for _, name := range a.scope.visible() {
		sym, _ := a.scope.Lookup(name)
		seen := *sym
		if _, ok := k.vars[name]; !ok {
			seen.read = read
		}
		scope.symbols[name] = &seen
	}
	probe := a.nested(scope)
	probe.grouped = k.props
	probe.checkExpr(e)
	return first
}

// positionIn returns where e first names the variable name, but in a property k holds.
func (k groupingKeys) positionIn(e ast.Expression, name string) ast.Position {
	grouped := map[ast.Node]struct{}{}
	is := func(v *string) bool { return v != nil && *v == name }
	for n := range ast.Walk(e) {
		switch v := n.(type) {
		case *ast.Property:
			if _, ok := k.props[v.String()]; ok {
				for m := range ast.Walk(v) {
					grouped[m] = struct{}{}
				}
			}
		case *ast.Variable:
			if _, ok := grouped[n]; !ok && v.Name == name {
				return v.Pos
			}
		case *ast.NodePattern:
			if is(v.Variable) {
				return v.Pos
			}
		case *ast.RelationshipPattern:
			if is(v.Variable) {
				return v.Pos
			}
		case *ast.PathPattern:
			if is(v.Variable) {
				return v.Pos
			}
		}
	}
	return positionOf(e)
}

// extractAggregation returns the FunctionInvocation if e is a direct
// aggregate call, otherwise false. Mirrors the IR helper but stays in
// sema so we do not depend on cypher/ir from cypher/sema.
func extractAggregation(e ast.Expression) (*ast.FunctionInvocation, bool) {
	fn, ok := e.(*ast.FunctionInvocation)
	if !ok {
		return nil, false
	}
	switch fn.Builtin() {
	case "count", "sum", "avg", "min", "max", "collect",
		"stdev", "stdevp", "percentilecont", "percentiledisc":
		return fn, true
	}
	return nil, false
}

// checkOrderByAggregation flags ORDER BY items that contain aggregation
// function calls when the surrounding projection does not aggregate
// itself. The openCypher rule: an aggregation in ORDER BY collapses
// rows to a group; the group must come from the projection.
func (a *analyser) checkOrderByAggregation(proj *ast.Projection) {
	if proj == nil || len(proj.OrderBy) == 0 {
		return
	}
	// If the projection itself contains an aggregation, ORDER BY may
	// reference aggregations freely (they fold over the same groups).
	for _, item := range proj.Items {
		if containsAggregation(item.Expr) {
			return
		}
	}
	for _, s := range proj.OrderBy {
		if containsAggregation(s.Expr) {
			a.error(invalidAggregationError(positionOf(s.Expr)))
			// Report once per ORDER BY item; do not flood with the
			// same error if the projection has none.
		}
	}
}

// positionOf returns the [ast.Position] of an expression by best effort.
// Expressions without a Pos field fall back to the zero Position.
func positionOf(e ast.Expression) ast.Position {
	switch v := e.(type) {
	case *ast.Variable:
		return v.Pos
	case *ast.Property:
		return v.Pos
	case *ast.FunctionInvocation:
		return v.Pos
	case *ast.BinaryOp:
		return v.Pos
	case *ast.UnaryOp:
		return v.Pos
	case *ast.IntLiteral:
		return v.Pos
	case *ast.FloatLiteral:
		return v.Pos
	case *ast.StringLiteral:
		return v.Pos
	case *ast.BoolLiteral:
		return v.Pos
	case *ast.NullLiteral:
		return v.Pos
	case *ast.ListLiteral:
		return v.Pos
	case *ast.MapLiteral:
		return v.Pos
	case *ast.LabelPredicate:
		return v.Pos
	case *ast.CaseExpression:
		return v.Pos
	case *ast.ReduceExpr:
		return v.Pos
	case *ast.ListComprehension:
		return v.Pos
	case *ast.PatternComprehension:
		return v.Pos
	case *ast.MapProjection:
		return v.Pos
	case *ast.SubscriptExpr:
		return v.Pos
	case *ast.SliceExpr:
		return v.Pos
	case *ast.ExistsSubquery:
		return v.Pos
	case *ast.CountSubquery:
		return v.Pos
	case *ast.CollectSubquery:
		return v.Pos
	}
	return ast.Position{}
}

// checkOrderByAfterCollapse analyses the ORDER BY of a DISTINCT or aggregating RETURN
// or WITH, whose columns are cols.
//
// DISTINCT and aggregation collapse the row identity, so the sort keys see the
// projected columns only (openCypher 9 §3.3.5; TCK ReturnOrderBy2 [13] `RETURN
// DISTINCT a.name ORDER BY a.age`, ReturnOrderBy6 [4]) and any other variable is
// undefined. A key may still reuse a projected expression, as a whole or inside a
// larger expression (ReturnOrderBy6 [3], WithOrderBy2 [23] / [24]); the planner
// rewrites such a sub-expression onto its column. A subquery or a pattern
// comprehension binds a name the projection removed anew (rmp #3851).
func (a *analyser) checkOrderByAfterCollapse(proj *ast.Projection, cols []returnedVar) {
	saved := a.scope
	a.scope, a.projected = newScope(), projectedTexts(proj)
	a.scope.parent = a.outer
	for _, c := range cols {
		a.scope.redefine(c.name, proj.Pos, c.typ)
	}
	for _, s := range proj.OrderBy {
		a.checkProjected(s.Expr)
	}
	a.scope, a.projected = saved, nil
}

// containsAggregation reports whether e (or any sub-expression) calls one
// of the openCypher aggregation functions. The classifier is a case-
// insensitive name match against a small canonical set; user-defined
// aggregations are out of scope for this static check.
func containsAggregation(e ast.Expression) bool {
	if e == nil {
		return false
	}
	switch v := e.(type) {
	case *ast.FunctionInvocation:
		if _, ok := extractAggregation(v); ok {
			return true
		}
		for _, arg := range v.Args {
			if containsAggregation(arg) {
				return true
			}
		}
	case *ast.BinaryOp:
		return containsAggregation(v.Left) || containsAggregation(v.Right)
	case *ast.UnaryOp:
		return containsAggregation(v.Operand)
	case *ast.Property:
		return containsAggregation(v.Receiver)
	case *ast.LabelPredicate:
		return containsAggregation(v.Receiver)
	case *ast.SubscriptExpr:
		return containsAggregation(v.Expr) || containsAggregation(v.Index)
	case *ast.SliceExpr:
		return containsAggregation(v.Expr) || containsAggregation(v.From) || containsAggregation(v.To)
	case *ast.CaseExpression:
		if containsAggregation(v.Subject) {
			return true
		}
		for _, alt := range v.Alternatives {
			if containsAggregation(alt.Condition) || containsAggregation(alt.Consequent) {
				return true
			}
		}
		return containsAggregation(v.ElseExpr)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if containsAggregation(el) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, val := range v.Values {
			if containsAggregation(val) {
				return true
			}
		}
	case *ast.MapProjection:
		if containsAggregation(v.Subject) {
			return true
		}
		for _, it := range v.Items {
			if it != nil && containsAggregation(it.Value) {
				return true
			}
		}
	case *ast.ReduceExpr:
		return containsAggregation(v.Init) ||
			containsAggregation(v.Source) ||
			containsAggregation(v.Projection)
	case *ast.ListComprehension:
		return containsAggregation(v.Source) ||
			containsAggregation(v.Predicate) ||
			containsAggregation(v.Projection)
	case *ast.PatternComprehension:
		return containsAggregation(v.Predicate) ||
			containsAggregation(v.Projection)
	}
	return false
}

// nondetInsideAggArg reports whether e contains an aggregation call whose
// argument transitively references a non-deterministic function (rand,
// randomUUID). openCypher classifies these as SyntaxError(NonConstantExpression)
// because their value varies per call, leaving aggregation results undefined.
// Returns the position of the offending non-deterministic call when found.
func nondetInsideAggArg(e ast.Expression) (ast.Position, bool) {
	if e == nil {
		return ast.Position{}, false
	}
	switch v := e.(type) {
	case *ast.FunctionInvocation:
		if _, ok := extractAggregation(v); ok {
			for _, arg := range v.Args {
				if pos, ok := containsNonDetCall(arg); ok {
					return pos, true
				}
			}
		}
		for _, arg := range v.Args {
			if pos, ok := nondetInsideAggArg(arg); ok {
				return pos, true
			}
		}
	case *ast.BinaryOp:
		if pos, ok := nondetInsideAggArg(v.Left); ok {
			return pos, true
		}
		return nondetInsideAggArg(v.Right)
	case *ast.UnaryOp:
		return nondetInsideAggArg(v.Operand)
	case *ast.Property:
		return nondetInsideAggArg(v.Receiver)
	case *ast.LabelPredicate:
		return nondetInsideAggArg(v.Receiver)
	case *ast.SubscriptExpr:
		if pos, ok := nondetInsideAggArg(v.Expr); ok {
			return pos, true
		}
		return nondetInsideAggArg(v.Index)
	case *ast.SliceExpr:
		if pos, ok := nondetInsideAggArg(v.Expr); ok {
			return pos, true
		}
		if pos, ok := nondetInsideAggArg(v.From); ok {
			return pos, true
		}
		return nondetInsideAggArg(v.To)
	case *ast.CaseExpression:
		if pos, ok := nondetInsideAggArg(v.Subject); ok {
			return pos, true
		}
		for _, alt := range v.Alternatives {
			if pos, ok := nondetInsideAggArg(alt.Condition); ok {
				return pos, true
			}
			if pos, ok := nondetInsideAggArg(alt.Consequent); ok {
				return pos, true
			}
		}
		return nondetInsideAggArg(v.ElseExpr)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if pos, ok := nondetInsideAggArg(el); ok {
				return pos, true
			}
		}
	case *ast.MapLiteral:
		for _, val := range v.Values {
			if pos, ok := nondetInsideAggArg(val); ok {
				return pos, true
			}
		}
	}
	return ast.Position{}, false
}

// containsNonDetCall reports whether e contains a call to one of the
// non-deterministic openCypher functions (rand, randomUUID). The classifier
// is case-insensitive and unqualified-only.
func containsNonDetCall(e ast.Expression) (ast.Position, bool) {
	if e == nil {
		return ast.Position{}, false
	}
	switch v := e.(type) {
	case *ast.FunctionInvocation:
		switch v.Builtin() {
		case "rand", "randomuuid":
			return v.Pos, true
		}
		for _, arg := range v.Args {
			if pos, ok := containsNonDetCall(arg); ok {
				return pos, true
			}
		}
	case *ast.BinaryOp:
		if pos, ok := containsNonDetCall(v.Left); ok {
			return pos, true
		}
		return containsNonDetCall(v.Right)
	case *ast.UnaryOp:
		return containsNonDetCall(v.Operand)
	case *ast.Property:
		return containsNonDetCall(v.Receiver)
	case *ast.LabelPredicate:
		return containsNonDetCall(v.Receiver)
	case *ast.SubscriptExpr:
		if pos, ok := containsNonDetCall(v.Expr); ok {
			return pos, true
		}
		return containsNonDetCall(v.Index)
	case *ast.SliceExpr:
		if pos, ok := containsNonDetCall(v.Expr); ok {
			return pos, true
		}
		if pos, ok := containsNonDetCall(v.From); ok {
			return pos, true
		}
		return containsNonDetCall(v.To)
	case *ast.CaseExpression:
		if pos, ok := containsNonDetCall(v.Subject); ok {
			return pos, true
		}
		for _, alt := range v.Alternatives {
			if pos, ok := containsNonDetCall(alt.Condition); ok {
				return pos, true
			}
			if pos, ok := containsNonDetCall(alt.Consequent); ok {
				return pos, true
			}
		}
		return containsNonDetCall(v.ElseExpr)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if pos, ok := containsNonDetCall(el); ok {
				return pos, true
			}
		}
	case *ast.MapLiteral:
		for _, val := range v.Values {
			if pos, ok := containsNonDetCall(val); ok {
				return pos, true
			}
		}
	}
	return ast.Position{}, false
}

// checkFunctionArgTypes performs a coarse static type-check on a handful
// of graph-built-in functions whose argument kind is constrained by the
// openCypher spec. The check fires only when the argument is a Variable
// whose scope symbol type is one of the kinds we can prove is definitely
// invalid for this function ("reject set"). Variables typed "any" /
// "value" / "" and complex expressions (function calls, parameters,
// literals, property access, …) fall through unchecked so we never
// flag a legitimate use.
//
// Reject-set per function (everything else is permitted):
//   - type(x):                rejects node, path        (only relationships have a type)
//   - labels(x):              rejects relationship, path (only nodes carry labels)
//   - keys(x):                rejects path              (nodes / relationships / maps all have keys)
//   - nodes(p), relationships(p): rejects node, relationship (must be a path)
//   - length(x):              rejects node, relationship (length is path-only here)
//   - size(x):                rejects node, relationship, path (size is for strings / lists)
//   - properties(x):          rejects scalar, list, path (Graph9 [5] to [7])
//
// A variable-length relationship variable ([relListType]) is rejected wherever
// a relationship is, except by size(): it holds a List (rmp #2912).
//
// The first failing argument surfaces InvalidArgumentType; subsequent
// arguments are not re-reported for the same invocation.
func (a *analyser) checkFunctionArgTypes(fn *ast.FunctionInvocation) {
	if fn == nil || len(fn.Args) == 0 {
		return
	}
	name := fn.Builtin()
	var reject map[string]bool
	switch name {
	case "type":
		reject = map[string]bool{"node": true, "path": true}
	case "labels":
		reject = map[string]bool{"relationship": true, "path": true}
	case "keys":
		reject = map[string]bool{"path": true}
	case "nodes", "relationships":
		reject = map[string]bool{"node": true, "relationship": true}
	case "length":
		reject = map[string]bool{"node": true, "relationship": true}
	case "size":
		reject = map[string]bool{"node": true, "relationship": true, "path": true}
	case "properties":
		switch typ := a.inferProjectedType(fn.Args[0]); typ {
		case "scalar", "list", "path":
			a.error(invalidBooleanOperandError(name, typ, positionOf(fn.Args[0])))
		}
		return
	default:
		return
	}
	v, ok := fn.Args[0].(*ast.Variable)
	if !ok {
		return
	}
	sym, exists := a.scope.Lookup(v.Name)
	if !exists {
		return
	}
	typ := sym.Type
	if typ == relListType {
		if name == "size" {
			return
		}
		typ = "relationship"
	}
	if !reject[typ] {
		return
	}
	a.error(invalidBooleanOperandError(name, typ, v.Pos))
}

// checkCreateRelationshipTypes flags every relationship pattern in pat
// that does NOT declare exactly one type and an explicit direction
// (CREATE) or that violates the simpler MERGE rules. requireDirection
// is true for CREATE (which forbids undirected relationships) and
// false for MERGE (which accepts them, matching either direction at
// runtime).
func (a *analyser) checkCreateRelationshipTypes(pat *ast.Pattern, requireDirection bool) {
	if pat == nil {
		return
	}
	for _, pp := range pat.Paths {
		a.checkPathPatternRelTypes(pp, requireDirection)
	}
}

// checkPathPatternRelTypes is the per-path implementation used by both
// CREATE and MERGE, before either introduces the pattern's variables. It reports:
//   - SyntaxError(VariableAlreadyBound) for a relationship an earlier clause
//     bound, which cannot be created (Create2 [23], Merge5 [26]). It is the only
//     error of such a relationship.
//   - SyntaxError(NoSingleRelationshipType) for relationships without
//     exactly one type label (zero types or union types).
//   - SyntaxError(CreatingVarLength) for variable-length relationships
//     (CREATE/MERGE require fixed-length per openCypher).
//   - SyntaxError(RequiresDirectedRelationship) for undirected
//     relationships when requireDirection is true (CREATE only).
func (a *analyser) checkPathPatternRelTypes(pp *ast.PathPattern, requireDirection bool) {
	if pp == nil {
		return
	}
	for el := pp.Head; el != nil; el = el.Next {
		if el.Relationship == nil {
			continue
		}
		if v := el.Relationship.Variable; v != nil {
			if sym, ok := a.scope.Lookup(*v); ok && !conflictsWith(sym.Type, "relationship") {
				a.error(variableAlreadyBoundError(*v, el.Relationship.Pos))
				continue
			}
		}
		if el.Relationship.Range != nil {
			a.error(invalidBooleanOperandError("relationship", "variable-length", el.Relationship.Pos))
		}
		if len(el.Relationship.Types) != 1 {
			a.error(invalidBooleanOperandError("relationship", "must have exactly one type", el.Relationship.Pos))
		}
		if requireDirection && el.Relationship.Direction == ast.RelDirectionNone {
			a.error(invalidBooleanOperandError("relationship", "must be directed", el.Relationship.Pos))
		}
	}
}

// checkPatternParameterProps flags every node or relationship pattern
// in pat whose Properties expression is a *ast.Parameter — the form
// `MATCH (n $param)` / `MATCH ()-[r $param]->()` is rejected by
// openCypher as InvalidParameterUse. The legal alternative is to bind
// the parameter via a literal map: `MATCH (n {key: $param})`.
func (a *analyser) checkPatternParameterProps(pat *ast.Pattern) {
	if pat == nil {
		return
	}
	for _, pp := range pat.Paths {
		a.checkPathPatternParameterProps(pp)
	}
}

// checkNonEmptyRelTypesAndLabels rejects any relationship-type or node-label
// name that is the empty string. In the openCypher property-graph data model
// every relationship carries exactly one non-empty type and every label has a
// non-empty name, so an empty backtick-quoted type or label — e.g.
// MATCH ()-[:“]->() or MATCH (n:“) — is not a legal predicate. Rejecting it
// at sema fixes the read-side defect (#1878) where an empty relationship type
// collided with the exec "no type filter" sentinel and matched EVERY edge
// (poisoning even an empty-first multi-type filter), and symmetrically rejects
// the CREATE ()-[:“]->() form that would otherwise persist an edge with an
// empty type. Property/map keys are not touched (an empty map key is a distinct,
// TCK-covered construct), only node labels and relationship types in patterns.
func (a *analyser) checkNonEmptyRelTypesAndLabels(pat *ast.Pattern) {
	if pat == nil {
		return
	}
	for _, pp := range pat.Paths {
		a.checkPathNonEmptyRelTypesAndLabels(pp)
	}
}

// checkPathNonEmptyRelTypesAndLabels is the per-path counterpart of
// [checkNonEmptyRelTypesAndLabels], used directly by MERGE (whose Pattern is a
// single *ast.PathPattern).
func (a *analyser) checkPathNonEmptyRelTypesAndLabels(pp *ast.PathPattern) {
	if pp == nil {
		return
	}
	for el := pp.Head; el != nil; el = el.Next {
		if el.Node != nil {
			a.checkNonEmptyLabelNames(el.Node.Labels, el.Node.Pos)
		}
		if el.Relationship != nil {
			for _, ty := range el.Relationship.Types {
				if ty == "" {
					a.error(emptyTypeOrLabelError("relationship type", el.Relationship.Pos))
				}
			}
		}
	}
}

// checkNonEmptyLabelNames rejects any empty label name in labels (an empty
// backtick identifier). Shared by the pattern checkers and by SET/REMOVE label
// items, so `SET n:``` / `REMOVE n:``` cannot persist or target an empty label
// (#1878).
func (a *analyser) checkNonEmptyLabelNames(labels []string, pos ast.Position) {
	for _, lbl := range labels {
		if lbl == "" {
			a.error(emptyTypeOrLabelError("node label", pos))
		}
	}
}

// checkPathPatternParameterProps is the per-path counterpart of
// [checkPatternParameterProps]. Walks each node/relationship in the
// path and rejects a bare *ast.Parameter receiver.
func (a *analyser) checkPathPatternParameterProps(pp *ast.PathPattern) {
	if pp == nil {
		return
	}
	for el := pp.Head; el != nil; el = el.Next {
		if el.Node != nil && el.Node.Properties != nil {
			if _, isParam := el.Node.Properties.(*ast.Parameter); isParam {
				a.error(invalidBooleanOperandError("node properties", "parameter as full predicate", el.Node.Pos))
			}
		}
		if el.Relationship != nil && el.Relationship.Properties != nil {
			if _, isParam := el.Relationship.Properties.(*ast.Parameter); isParam {
				a.error(invalidBooleanOperandError("relationship properties", "parameter as full predicate", el.Relationship.Pos))
			}
		}
	}
}
