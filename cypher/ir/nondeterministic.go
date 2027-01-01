package ir

// nondeterministic.go — the deny-set of scalar functions whose result is not
// (pure ∧ row-local).
//
// It lives here, in the IR package, because it has TWO consumers that must never
// disagree:
//
//   - the physical builder's morsel-parallel fused scan (#1682), which must not
//     evaluate such a call independently per worker; and
//   - [applyProjectionTail]'s ORDER BY … SKIP … LIMIT fusion (#2509), which must
//     not emit Skip(s) over Top(s+k) when s or k would be evaluated twice — once
//     for the fused bound and once for the Skip — and could yield two different
//     numbers.
//
// A second copy of the set in the planner would be a second place to forget a
// function name, so the set is defined once and exported for the cypher package
// to reach.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// nonDeterministicFuncs is the deny-set. Two evaluations of the same call can
// yield different values.
//
// Two groups (cypher-expert sign-off):
//
//   - rand / randomUUID: non-deterministic per call;
//   - the zero-argument "clock" temporal constructors: even though GoGraph freezes
//     one per-query "now" in the shared registry (newNowAwareRegistry) so two
//     evaluations would in fact observe the same instant, they are rejected as
//     cheap, unambiguous insurance — these queries are rare and the safety margin
//     is worth more than the optimisation. Argument-bearing temporal forms
//     (date('2020-01-01'), datetime(n.ts)) are pure and are NOT in this set.
//
// Names are matched case-insensitively against the call's bare function name; the
// no-namespace assumption matches the built-in registry's flat namespace.
var nonDeterministicFuncs = map[string]struct{}{
	"rand":          {},
	"randomuuid":    {},
	"timestamp":     {},
	"date":          {},
	"datetime":      {},
	"localdatetime": {},
	"time":          {},
	"localtime":     {},
}

// IsNonDeterministicCall reports whether fn is a call the engine must not
// evaluate more than once and expect the same answer: a function of the host not
// declared pure ([ast.FunctionInvocation.Volatile]), rand / randomUUID (always
// non-deterministic), or a ZERO-ARGUMENT temporal clock constructor (date(),
// datetime(), localdatetime(), time(), localtime(), timestamp()). The temporal
// names are only non-deterministic in their no-argument clock form; an
// argument-bearing call (date('2020-01-01'), datetime(n.ts)) is pure and is not
// rejected. rand / randomUUID are rejected regardless of arguments.
func IsNonDeterministicCall(fn *ast.FunctionInvocation) bool {
	if fn == nil {
		return false
	}
	if fn.Volatile {
		return true // a function of the host (rmp #3864)
	}
	name := fn.Builtin() // "" for apoc.* and for a pure function of the host
	if _, ok := nonDeterministicFuncs[name]; !ok {
		return false
	}
	switch name {
	case "rand", "randomuuid":
		return true // non-deterministic for any argument shape
	default:
		// Temporal constructor: only the zero-argument clock form is rejected.
		return len(fn.Args) == 0
	}
}

// ExprIsDeterministic reports whether e is safe to evaluate twice, or in another place of
// the plan where its variables have a value too. It is the gate [applyProjectionTail] applies
// to a SKIP or LIMIT expression before fusing, because the fused shape resolves the offset
// once for the Top bound and once for the Skip above it. It is false for an expression that
// holds a pattern or a subquery, whose variables a caller does not see, and for one of a kind
// it does not know ([ast.ReadsPartsOnly]).
func ExprIsDeterministic(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		if fn, ok := n.(*ast.FunctionInvocation); ok && IsNonDeterministicCall(fn) || !ast.ReadsPartsOnly(n) {
			return false
		}
	}
	return true
}
