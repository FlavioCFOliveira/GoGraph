package ir

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// subquery_scope.go — what the body of an EXISTS, COUNT or COLLECT subquery sees of the
// outer query.
//
// The variables of the outer query are visible in every clause of the body, and no clause
// binds one of them again ([sema.Analyse] refuses that). So a WITH of the body
// drops only what the body bound: in `COUNT { MATCH (m) WITH m AS q MATCH (a) … }` the
// second MATCH still names the outer a (rmp #3882). Neo4j 5.26 does the same; neither the
// TCK nor CIP2015-05-13-EXISTS has a WITH that drops an outer variable.
//
// A plan has no such second scope: its variables are the columns of the row, and a
// projection keeps those of its items. [translator.subqueryBody] therefore projects an
// outer variable through each WITH that stands before a later use of it.
//
// A CALL { … } subquery has another rule, that only an importing WITH passes variables,
// and is not translated here ([translator.callSubqueryClause]).

// subqueryBody translates one branch of the body of an EXISTS, COUNT or COLLECT subquery
// over arg, the leaf that holds the variables of the outer query. The plan ends in the
// [ProduceResults] of the branch's RETURN, if it has one.
func (t *translator) subqueryBody(q *ast.SingleQuery, arg *Argument) (LogicalPlan, error) {
	s := subqueryScope{t: t, outer: t.facts(arg).live, leaf: arg}
	s.findUses(q)
	plan := LogicalPlan(arg)
	var err error
	for i, rc := range q.ReadingClauses {
		if w, ok := rc.(*ast.With); ok {
			plan, err = s.with(w, i, plan)
		} else {
			plan, err = t.readingClause(rc, plan)
		}
		if err != nil {
			return nil, err
		}
	}
	// The body's TRAILING projection is PART of the body, and dropping it was a wrong
	// ANSWER, not a lost optimisation (rmp #2675, #2779): COUNT and EXISTS ask how many
	// rows the body gives AFTER its own RETURN, with its DISTINCT, SKIP, LIMIT and
	// aggregation. `COUNT { MATCH (a)-[:K]->(x) RETURN count(*) }` counts one row, and
	// EXISTS of an aggregating body is true over an empty input.
	//
	// Read at github.com/neo4j/neo4j, release tag 2026.07.1 (commit
	// f213380f812b820a1b312e2ea52cb3d8f1931ccc),
	// community/cypher/cypher-planner/src/main/scala/org/neo4j/cypher/internal/compiler/ast/convert/plannerQuery/CreateIrExpressions.scala:
	// `case countExpression @ CountExpression(q)` converts the WHOLE body query, then
	// either overrides its final horizon with `AggregatingQueryProjection(count(*))` —
	// permitted only for a plain projection that cannot change the row count — or appends
	// a TAIL carrying that aggregation over the body's own output. `case existsExpression
	// @ ExistsExpression(q)` converts the body with no override at all.
	if q.Return == nil {
		return plan, nil
	}
	ret, plan, err := s.returns(q.Return, len(q.ReadingClauses), plan)
	if err != nil {
		return nil, err
	}
	return t.returnClause(ret, plan)
}

// subqueryScope is the translation of one branch of a subquery body.
type subqueryScope struct {
	t     *translator
	outer nameView
	// leaf is the argument at the bottom of the plan so far.
	leaf *Argument
	// names are the outer variables the branch mentions, in order of their first
	// mention, and lastUse the last place that reads each ([subqueryScope.findUses]).
	names   []string
	lastUse map[string]int
}

// findUses records the last use of every outer variable. The items of clause i read the
// row below its projection, place 2i; its ORDER BY and WHERE read the row above when it
// collapses rows, place 2i+1. Any other clause i is place 2i.
func (s *subqueryScope) findUses(q *ast.SingleQuery) {
	s.lastUse = make(map[string]int)
	use := func(n ast.Node, place int) {
		for name := range mentionedNames(n) {
			if !s.outer.has(name) || isTranslatorInternalVar(name) {
				continue
			}
			if _, seen := s.lastUse[name]; !seen {
				s.names = append(s.names, name)
			}
			s.lastUse[name] = max(place, s.lastUse[name])
		}
	}
	projection := func(p *ast.Projection, where *ast.Where, i int) {
		for _, it := range p.Items {
			use(it.Expr, 2*i)
		}
		above := 2 * i
		if p.Distinct || hasAggregate(p) {
			above++
		}
		for _, key := range p.OrderBy {
			use(key.Expr, above)
		}
		if where != nil {
			use(where.Predicate, above)
		}
	}
	for i, rc := range q.ReadingClauses {
		if w, ok := rc.(*ast.With); ok {
			projection(w.Projection, w.Where, i)
		} else {
			use(rc, 2*i)
		}
	}
	if q.Return != nil {
		projection(q.Return.Projection, nil, len(q.ReadingClauses))
	}
}

// dropped returns the outer variables that are read above the projection p of clause i
// and that p does not keep.
func (s *subqueryScope) dropped(p *ast.Projection, i int) []*ast.ProjectionItem {
	if p.All {
		return nil
	}
	columns := make(map[string]struct{}, len(p.Items))
	for _, it := range p.Items {
		columns[projectionColumnName(it)] = struct{}{}
	}
	var out []*ast.ProjectionItem
	for _, name := range s.names {
		if _, kept := columns[name]; !kept && s.lastUse[name] > 2*i {
			out = append(out, &ast.ProjectionItem{Expr: &ast.Variable{Name: name}})
		}
	}
	return out
}

// with translates the WITH w, clause i of the body, over child.
//
// The outer variables have one value in the whole body, so to project them too changes
// neither the rows of a DISTINCT nor the groups of an aggregation. It would turn an
// aggregation without grouping keys into one with, which gives no row for no input:
// that one keeps to itself, and its row joins the outer variables afterwards.
func (s *subqueryScope) with(w *ast.With, i int, child LogicalPlan) (LogicalPlan, error) {
	add := s.dropped(w.Projection, i)
	if len(add) == 0 {
		return s.t.readingClause(w, child)
	}
	proj := *w.Projection
	if slices.ContainsFunc(proj.Items, func(it *ast.ProjectionItem) bool { return !containsAggregate(it.Expr) }) {
		proj.Items = slices.Concat(proj.Items, add)
		cp := *w
		cp.Projection = &proj
		return s.t.readingClause(&cp, child)
	}
	proj.OrderBy = nil // one row
	plan, err := s.t.readingClause(&ast.With{Projection: &proj, Pos: w.Pos, EndPos: w.EndPos}, child)
	if err != nil {
		return nil, err
	}
	columns := make([]string, len(proj.Items))
	for j, it := range proj.Items {
		columns[j] = projectionColumnName(it)
	}
	plan = s.besideOuter(plan, columns)
	if w.Where == nil {
		return plan, nil
	}
	// Every item aggregates, so there is no projected expression a predicate could repeat.
	return s.t.translateExistsPredicate(w.Where.Predicate, plan)
}

// returns prepares the RETURN r, clause i of the body, over child: the sort keys of one
// that collapses rows may read outer variables, which are gone above it. It is then a
// WITH that keeps them and a RETURN of its columns.
func (s *subqueryScope) returns(r *ast.Return, i int, child LogicalPlan) (*ast.Return, LogicalPlan, error) {
	if len(s.dropped(r.Projection, i)) == 0 {
		return r, child, nil
	}
	items := make([]*ast.ProjectionItem, len(r.Projection.Items))
	columns := &ast.Projection{Pos: r.Projection.Pos}
	for j, it := range r.Projection.Items {
		name := projectionColumnName(it)
		cp := *it
		cp.Alias = &name
		items[j] = &cp
		columns.Items = append(columns.Items, &ast.ProjectionItem{Expr: &ast.Variable{Name: name}})
	}
	proj := *r.Projection
	proj.Items = items
	plan, err := s.with(&ast.With{Projection: &proj, Pos: r.Pos, EndPos: r.EndPos}, i, child)
	return &ast.Return{Projection: columns, Pos: r.Pos, EndPos: r.EndPos}, plan, err
}

// besideOuter returns the rows of plan, which hold columns, with the outer variables
// beside them: plan runs as a CALL { … } over a new leaf, which takes the place of the
// one plan starts from.
func (s *subqueryScope) besideOuter(plan LogicalPlan, columns []string) LogicalPlan {
	tag := nextArgTag()
	outer := s.t.facts(s.leaf)
	leaf := s.t.argument(outer, false, s.leaf.Tag)
	s.leaf.Tag = tag
	s.leaf = leaf
	return NewCallSubquery(leaf, NewProduceResults(columns, plan), []uint32{tag}, columns, false)
}
