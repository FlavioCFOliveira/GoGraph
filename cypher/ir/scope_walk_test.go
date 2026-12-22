package ir

// scope_walk_test.go — the reference of scope.go: every fact the translator keeps
// per plan, computed by walking the plan. These walks were the implementation until
// rmp #3800; they are the definition the incremental facts must meet.

import (
	"maps"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// collectAllVars returns the deduplicated union of [LogicalPlan.Vars] across
// plan and every plan in its transitive [LogicalPlan.Children] subtree.
//
// This is the correct seed for "what does the outer scope bind" reasoning
// (shared-variable detection in OPTIONAL MATCH and multi-pattern MATCH).
// Order preserves first-seen position to keep diagnostic output stable.
func collectAllVars(plan LogicalPlan) []string {
	if plan == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	var walk func(p LogicalPlan)
	walk = func(p LogicalPlan) {
		if p == nil {
			return
		}
		for _, v := range p.Vars() {
			if v == "" {
				continue
			}
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
		for _, c := range p.Children() {
			walk(c)
		}
	}
	walk(plan)
	return out
}

// liveOutputVars returns the variables that are actually in scope at the
// top of plan, respecting Projection / EagerAggregation scoping. The
// physical layer's post-projection schema reset deletes upstream-only
// variables; the IR layer must mirror that pruning when deciding whether
// a subsequent MATCH should treat a variable as bound (and emit a
// destination- or relationship-rebinding equality Selection).
//
// Walker semantics:
//   - Projection / EagerAggregation: stop and return the projected names
//     (the operator's own Vars()). Upstream variables NOT among them are
//     no longer in scope.
//   - Passthrough operators (Selection, Sort, Top, Limit, Distinct,
//     NamedPath, Eager, ProduceResults): descend to child. The operator
//     adds no new bindings of its own beyond what child provides.
//   - Subquery-filter operators (SemiApply, AntiSemiApply): return the
//     OUTER side's live outputs only. Their Children() is
//     {Outer, Inner}, but their own Vars() is documented as
//     "only outer variables are visible downstream" (see
//     [SemiApply.Vars] / [AntiSemiApply.Vars]), and openCypher agrees:
//     CIP2015-05-13-EXISTS states that "any variables introduced in an
//     <ExistentialSubquery> are not available outside the subquery
//     context". Walking Inner would leak the subquery's private
//     bindings into the enclosing scope.
//   - RollUpApply: the OUTER side's live outputs plus CollectVar, which
//     mirrors [RollUpApply.Vars] — the pattern-comprehension list is
//     visible downstream, the Inner pattern's own variables are not.
//   - Foreach: the OUTER side's live outputs only, mirroring
//     [Foreach.Vars] ("FOREACH introduces no variable visible after it").
//     The loop variable and everything the body binds are scoped to the
//     body: foreachClause builds Inner as
//     Argument <- Unwind(expr AS loopVar) <- body updating clauses.
//   - Producers (Scan, Expand, OptionalExpand, VarLengthExpand, Argument,
//     Apply, CorrelatedApply, OptionalApply, Unwind, ProcedureCall, …):
//     return the union of self.Vars() and any in-scope child output
//     (because these operators APPEND their own bindings to the
//     upstream row layout).
//
// THE INVARIANT, for whoever adds the next operator: the default branch
// computes self.Vars() ∪ ⋃ liveOutputVars(child), which is correct ONLY for
// operators that forward EVERY child's bindings downstream. Any operator whose
// Vars() drops a child needs its own arm here. That property is enforced
// mechanically, not by review — see TestLiveOutputVarsCoversEveryOperator in
// live_output_vars_scope_test.go, which enumerates every LogicalPlan
// implementation in this package and fails when a new one appears
// unclassified.
func liveOutputVars(plan LogicalPlan) map[string]struct{} { // case-per-operator dispatch
	if plan == nil {
		return nil
	}
	out := map[string]struct{}{}
	switch p := plan.(type) {
	case *Projection:
		for _, v := range p.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		return out
	case *EagerAggregation:
		for _, v := range p.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		return out
	case *SemiApply:
		// Outer only — the Inner side's bindings are private to the
		// subquery. Without this case the default branch below walks
		// Children(), which includes Inner.
		return liveOutputVars(p.Outer)
	case *AntiSemiApply:
		return liveOutputVars(p.Outer)
	case *RollUpApply:
		out = liveOutputVars(p.Outer)
		if out == nil {
			out = map[string]struct{}{}
		}
		if p.CollectVar != "" {
			out[p.CollectVar] = struct{}{}
		}
		return out
	case *Foreach:
		// Outer only. Foreach.Vars() is Outer.Vars(): the loop variable and
		// the body's bindings are scoped to the body and are not visible
		// after the FOREACH.
		return liveOutputVars(p.Outer)
	case *CallSubquery:
		// The outer side's live outputs and the returned columns. The body's
		// own bindings are private to it (rmp #2046).
		out = liveOutputVars(p.Outer)
		if out == nil {
			out = map[string]struct{}{}
		}
		for _, c := range p.Columns {
			out[c] = struct{}{}
		}
		return out
	case *Selection, *Sort, *Top, *Limit, *Distinct, *Skip, *NamedPath, *Eager, *ProduceResults:
		for _, c := range plan.Children() {
			for k := range liveOutputVars(c) {
				out[k] = struct{}{}
			}
		}
		return out
	default:
		// Producer / appender: union of self Vars() and child live outputs.
		for _, v := range plan.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for k := range liveOutputVars(c) {
				out[k] = struct{}{}
			}
		}
		return out
	}
}

// liveOutputVarSlice returns the variables in scope at the top of plan as a
// slice, in a DETERMINISTIC order, for callers that must build an [Argument]
// rather than test membership.
//
// It is the intersection of [collectAllVars] (which fixes the order:
// first-seen in a pre-order walk) with [liveOutputVars] (which fixes the
// membership: scope-accurate). Deriving membership from the existing walker
// rather than duplicating its operator switch is deliberate — a second copy
// would silently diverge the first time an operator is added to only one of
// them. The intersection is exactly liveOutputVars, because that walker only
// ever returns names some node in the subtree reports from Vars(), and
// collectAllVars unions precisely those.
//
// Order matters because the slice becomes [Argument.Variables], which
// [Explain] renders and the plan-stability tests compare; a map iteration
// order would make the rendered plan differ run to run.
//
// The intersection is only equal to liveOutputVars while every name an arm
// emits also appears in some node's Vars() within the subtree. That holds
// today, but it is not structural: the [RollUpApply] arm is the one that emits
// a name (CollectVar) DIRECTLY rather than via an operator's Vars(), and it is
// safe purely because CollectVar happens to be in [RollUpApply.Vars] too. An
// arm added later that emits a name with no matching Vars() entry would make
// the intersection silently NARROWER than the scope — reintroducing the
// too-narrow failure this helper exists to prevent.
//
// Rather than only detect that, the loop below repairs it: any live name the
// ordered walk did not supply is appended in sorted order. The check is exact
// and free — out is a deduplicated subset of live, so len(out) < len(live) iff
// some live name was missing — and sorting keeps the result deterministic.
// Repairing rather than panicking is deliberate: this runs on the plan-build
// path, and a narrowed correlation set is a silent wrong answer. Note the
// repair does NOT widen the scope: appending the unreachable names makes the
// result exactly liveOutputVars, which is the scope set, never the wider
// collectAllVars set whose use here was the defect in the first place.
func liveOutputVarSlice(plan LogicalPlan) []string {
	if plan == nil {
		return nil
	}
	live := liveOutputVars(plan)
	if len(live) == 0 {
		return nil
	}
	ordered := collectAllVars(plan)
	out := make([]string, 0, len(live))
	for _, v := range ordered {
		if _, ok := live[v]; ok {
			out = append(out, v)
		}
	}
	if len(out) == len(live) {
		return out
	}
	// Some live name was not reachable through collectAllVars. Recover the
	// remainder deterministically so the scope can never be narrowed.
	seen := make(map[string]struct{}, len(out))
	for _, v := range out {
		seen[v] = struct{}{}
	}
	missing := make([]string, 0, len(live)-len(out))
	for v := range live {
		if _, ok := seen[v]; !ok {
			missing = append(missing, v)
		}
	}
	slices.Sort(missing)
	return append(out, missing...)
}

// liveRelVars returns the set of relationship-variable names in scope
// at the top of plan, by walking the same scopes as [liveOutputVars]
// but only collecting RelVars from Expand-family operators. Used by
// VLE construction to populate ExcludedRelVars without dragging node
// or path variables into the exclusion list.
func liveRelVars(plan LogicalPlan) map[string]struct{} {
	out := map[string]struct{}{}
	if plan == nil {
		return out
	}
	switch p := plan.(type) {
	case *Projection:
		// After projection only the projected names remain. We cannot
		// know which projected name was a rel variable without
		// schema-type info, so conservatively descend into the child
		// for rel vars and intersect with the projection's output set.
		live := map[string]struct{}{}
		for _, v := range p.Vars() {
			if v != "" {
				live[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for r := range liveRelVars(c) {
				if _, ok := live[r]; ok {
					out[r] = struct{}{}
				}
			}
		}
		return out
	case *EagerAggregation:
		live := map[string]struct{}{}
		for _, v := range p.Vars() {
			if v != "" {
				live[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for r := range liveRelVars(c) {
				if _, ok := live[r]; ok {
					out[r] = struct{}{}
				}
			}
		}
		return out
	}
	switch n := plan.(type) {
	case *Expand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	case *OptionalExpand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	case *VarLengthExpand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	}
	for _, c := range plan.Children() {
		for r := range liveRelVars(c) {
			out[r] = struct{}{}
		}
	}
	return out
}

// outputVarSet returns the variables exposed by plan as a set.
func outputVarSet(plan LogicalPlan) map[string]struct{} {
	if plan == nil {
		return nil
	}
	vs := plan.Vars()
	out := make(map[string]struct{}, len(vs))
	for _, v := range vs {
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
}

// collectScopeExtras adds to hidden the hidden passthrough items, and to paths
// the named-path variables, of the scope at the top of plan. It follows the
// same scope edges as [liveOutputVars]: it stops at a [Projection] or an
// [EagerAggregation] and enters only the outer side of an operator whose inner
// side is a private subquery scope.
func collectScopeExtras(plan LogicalPlan, hidden, paths map[string]struct{}) {
	switch p := plan.(type) {
	case nil:
		return
	case *Projection:
		for _, it := range p.Items {
			if it.Hidden {
				hidden[it.Name] = struct{}{}
			}
		}
	case *EagerAggregation:
		return
	case *NamedPath:
		if p.PathName != "" {
			paths[p.PathName] = struct{}{}
		}
		collectScopeExtras(p.Child, hidden, paths)
	case *SemiApply:
		collectScopeExtras(p.Outer, hidden, paths)
	case *AntiSemiApply:
		collectScopeExtras(p.Outer, hidden, paths)
	case *RollUpApply:
		collectScopeExtras(p.Outer, hidden, paths)
	case *Foreach:
		collectScopeExtras(p.Outer, hidden, paths)
	case *CallSubquery:
		collectScopeExtras(p.Outer, hidden, paths)
	default:
		for _, c := range plan.Children() {
			collectScopeExtras(c, hidden, paths)
		}
	}
}

// rowDistinctVars returns the variables of child whose value is a different
// entity on every row child emits: the variables of the entities created on
// child's spine above any operator that could repeat a row, and the variable
// of the leaf scan or seek when every operator above it maps one row to at
// most one row without renaming it.
func rowDistinctVars(p LogicalPlan) map[string]struct{} {
	out := map[string]struct{}{}
	renamed := false
	for p != nil {
		switch n := p.(type) {
		case *CreateNode:
			out[n.NodeVar] = struct{}{}
		case *CreateRelationship:
			out[n.RelVar] = struct{}{}
		case *Projection:
			for _, it := range n.Items {
				if v, ok := it.Expr.(*ast.Variable); !ok || v.Name != it.Name {
					renamed = true
				}
			}
		case *Selection, *SetProperty, *SetAllProperties, *SetLabels, *RemoveLabels,
			*RemoveProperty, *DeleteNode, *DeleteRelationship, *DetachDelete:
		case *AllNodesScan:
			addLeafVar(out, n.NodeVar, renamed)
			return out
		case *NodeByLabelScan:
			addLeafVar(out, n.NodeVar, renamed)
			return out
		case *NodeByIndexSeek:
			addLeafVar(out, n.NodeVar, renamed)
			return out
		case *NodeByIndexRangeScan:
			addLeafVar(out, n.NodeVar, renamed)
			return out
		default:
			return out
		}
		ch := p.Children()
		if len(ch) != 1 {
			return out
		}
		p = ch[0]
	}
	return out
}

// addLeafVar adds the leaf scan's variable v to out unless a projection above
// the leaf renamed a variable (and so may have rebound v).
func addLeafVar(out map[string]struct{}, v string, renamed bool) {
	if !renamed {
		out[v] = struct{}{}
	}
}

// scopeStatements are statements whose scopes the TCK does not combine: chains of
// each clause that opens, ends or hides a scope.
var scopeStatements = []string{
	"MATCH (a) OPTIONAL MATCH (b) OPTIONAL MATCH p = (c)-[r]->(d) MATCH (a)-[s]->(e) RETURN *",
	"MATCH p = (a)-->(b) WITH a, p MATCH (b) OPTIONAL MATCH (b)-[r]->(a) WITH * MATCH ()-[r]->() RETURN *",
	"MATCH (a) OPTIONAL MATCH (x) WHERE EXISTS { MATCH (x)-->(y) OPTIONAL MATCH (y)-->(z) } MATCH (y) RETURN *",
	"MATCH (a) WITH a.k AS k ORDER BY a.j OPTIONAL MATCH (b {k: k}) OPTIONAL MATCH (b)-->(c) WITH * RETURN *",
	"MATCH (a) CALL { WITH a MATCH (a)-[r]->(b) RETURN b } CALL { MATCH (b) RETURN b AS c } MATCH (c)-[s]->(d) RETURN *",
	"MATCH (a) RETURN [(a)-[r]->(b) | b.k] AS x, size([(b)-->(c) WHERE c.k = 1 | c]) AS y, a AS z ORDER BY a.k",
	"CREATE (a) CREATE (b) MERGE (c:C) MERGE (a)-[r:R]->(c) SET a.k = 1 WITH a, b DELETE b WITH a MERGE (d:D) RETURN *",
	"MATCH (a) FOREACH (x IN [1] | CREATE (b) SET b.k = x) WITH a MATCH (b) FOREACH (y IN [1] | SET a.k = y) RETURN *",
	"MATCH (a), (b), (a)-[r]->(c), p = (d)-[*1..2]->(b) MATCH (c)-[r]->() RETURN *",
	"UNWIND [1] AS x UNWIND [2] AS y WITH x, count(y) AS n MATCH (y) WITH DISTINCT n, y ORDER BY n LIMIT 1 RETURN *",
	"MATCH (a) RETURN a UNION MATCH (b) RETURN b AS a",
}

func setOf(v nameView) map[string]struct{} {
	out := map[string]struct{}{}
	for _, n := range v.slice() {
		out[n] = struct{}{}
	}
	return out
}

// TestPlanFactsMatchWalks translates the statements of the TCK, and compares, for
// every plan the translator kept facts of, each fact with the walk that defines it.
func TestPlanFactsMatchWalks(t *testing.T) {
	e := testfw.Begin(t)
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	queries := slices.Clone(scopeStatements)
	for range 300 {
		// The walks cost the square of the plan: the few statements of tens of
		// kilobytes are left out.
		if q := scenarios[e.Rand().IntN(len(scenarios))].Query; len(q) < 2000 {
			queries = append(queries, q)
		}
	}
	compared, failed := 0, 0
	for i, q := range queries {
		tree, err := parser.Parse(q)
		if err != nil {
			if i < len(scopeStatements) {
				t.Fatalf("%s: %v", q, err)
			}
			continue
		}
		tr := &translator{}
		if _, err := tr.query(tree); err != nil {
			continue
		}
		for p, f := range tr.known {
			compared++
			for name, pair := range map[string][2]map[string]struct{}{
				"all":      {setOf(f.all), collectPlanVars(p)},
				"live":     {setOf(f.live), nonNil(liveOutputVars(p))},
				"vars":     {setOf(f.vars), nonNil(outputVarSet(p))},
				"rels":     {setOf(f.rels), liveRelVars(p)},
				"distinct": {setOf(f.rowDistinct()), withoutEmpty(rowDistinctVars(p))},
			} {
				if !maps.Equal(pair[0], pair[1]) {
					failed++
					t.Errorf("%s\n%s of %T: kept %v, walk %v", q, name, p, slices.Sorted(maps.Keys(pair[0])), slices.Sorted(maps.Keys(pair[1])))
				}
			}
			hidden, paths := map[string]struct{}{}, map[string]struct{}{}
			collectScopeExtras(p, hidden, paths)
			if !maps.Equal(setOf(f.hidden), hidden) || !maps.Equal(setOf(f.paths), paths) || f.deletes != ContainsDelete(p) {
				failed++
				t.Errorf("%s\n%T: kept hidden %v, paths %v, deletes %v; walk %v, %v, %v", q, p,
					f.hidden.slice(), f.paths.slice(), f.deletes, hidden, paths, ContainsDelete(p))
			}
			if n := f.all.size(); n != len(setOf(f.all)) {
				t.Errorf("%s\nall of %T holds a name twice: %v", q, p, f.all.slice())
			}
			if failed > 10 {
				t.FailNow()
			}
		}
	}
	if compared < 200 {
		t.Fatalf("%d plans compared", compared)
	}
}

func collectPlanVars(p LogicalPlan) map[string]struct{} {
	out := map[string]struct{}{}
	for _, v := range collectAllVars(p) {
		out[v] = struct{}{}
	}
	return out
}

func nonNil(m map[string]struct{}) map[string]struct{} {
	if m == nil {
		return map[string]struct{}{}
	}
	return m
}

func withoutEmpty(m map[string]struct{}) map[string]struct{} {
	delete(m, "")
	return m
}
