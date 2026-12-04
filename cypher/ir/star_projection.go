package ir

import (
	"slices"
	"strings"
)

// starProjectionVars returns the variables a `*` projection (`RETURN *`,
// `WITH *`) forwards from plan: every user-visible variable in scope at the top
// of plan, sorted by name.
//
// The set is the scope set, [liveOutputVars], not the wider [collectAllVars]:
// a variable that an earlier WITH dropped is not in scope and is not projected.
// From the scope it removes two kinds of name the query author never bound:
//
//   - synthetic names minted by the translator — anonymous pattern entities
//     (`__anon_N`, [IsSyntheticVar]), aggregate slots (`__agg_N`) and
//     pattern-comprehension slots (`__pc_N`);
//   - hidden passthrough items of the closest projection ([ProjectionItem.Hidden]),
//     which carry a pre-projection variable only so a WITH's WHERE or ORDER BY
//     can read it (`WITH a.name AS name WHERE a.x = 1`): `a` is not in scope
//     after that WITH.
//
// It adds the named paths bound in the current scope ([NamedPath.PathName]):
// [liveOutputVars] treats NamedPath as a passthrough, so `p` in
// `MATCH p = (a)-->(b) RETURN *` would otherwise be dropped.
//
// The columns are sorted because the openCypher TCK fixes that order:
// `MATCH p = (a)-->(b) RETURN *` has header `a | b | p` (Return7 [1]), and
// `UNWIND xs AS x UNWIND ys AS y UNWIND zs AS z RETURN *` has header
// `x | xs | y | ys | z | zs` (Unwind1 [13]), which is neither binding order nor
// its reverse. The TCK reference harness compares headers as ordered lists
// (rmp #3212, #3213).
func starProjectionVars(plan LogicalPlan) []string {
	live := liveOutputVars(plan)
	if live == nil {
		live = map[string]struct{}{}
	}
	hidden := map[string]struct{}{}
	paths := map[string]struct{}{}
	collectScopeExtras(plan, hidden, paths)
	for v := range paths {
		live[v] = struct{}{}
	}
	out := make([]string, 0, len(live))
	for v := range live {
		if v == "" || isTranslatorInternalVar(v) {
			continue
		}
		if _, h := hidden[v]; h {
			continue
		}
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// isTranslatorInternalVar reports whether name is a variable the translator
// minted: an anonymous entity, an aggregate slot or a pattern-comprehension
// slot.
func isTranslatorInternalVar(name string) bool {
	return IsSyntheticVar(name) || strings.HasPrefix(name, "__agg_") || strings.HasPrefix(name, "__pc_")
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
