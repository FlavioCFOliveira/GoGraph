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
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// callKind says how the value of a call can change.
type callKind uint8

const (
	// callPure is a call whose value depends on its arguments and the graph alone.
	callPure callKind = iota
	// callClock is a clock that the engine stops for the statement: without an argument it gives the
	// same instant in every row, and another one in the next statement.
	callClock
	// callChanging is a call that can give another value in the next row.
	callChanging
)

// changingFuncs is the one list of the functions that are not pure, by their full name in lower case.
//
//   - rand / randomUUID give another value each time;
//   - the clocks. The engine gives a statement one instant for the bare names and .statement, and one
//     for .transaction (nowAwareRegistry in package cypher, rmp #4274). X.realtime reads the clock of
//     the host at each call.
//
// Two users ask for less than the kind: [IsNonDeterministicCall] takes every clock without an argument
// for non-deterministic, and changesInStatement only what differs between two rows.
var changingFuncs = func() map[string]callKind {
	m := map[string]callKind{"rand": callChanging, "randomuuid": callChanging, "timestamp": callClock}
	for _, clock := range []string{"date", "datetime", "localdatetime", "time", "localtime"} {
		m[clock], m[clock+".statement"], m[clock+".transaction"] = callClock, callClock, callClock
		m[clock+".realtime"] = callChanging
	}
	return m
}()

// kindOfCall returns the kind of fn. A function of the host is changing unless it is declared pure
// ([ast.FunctionInvocation.Volatile], rmp #3864).
func kindOfCall(fn *ast.FunctionInvocation) callKind {
	switch {
	case fn.Volatile:
		return callChanging
	case fn.Host:
		return callPure
	case len(fn.Namespace) == 0:
		return changingFuncs[strings.ToLower(fn.Name)]
	case len(fn.Namespace) == 1:
		return changingFuncs[strings.ToLower(fn.Namespace[0]+"."+fn.Name)]
	}
	return callPure
}

// IsNonDeterministicCall reports whether fn is a call the engine must not
// evaluate more than once and expect the same answer: a function of the host not
// declared pure ([ast.FunctionInvocation.Volatile]), rand / randomUUID (always
// non-deterministic), the clock of the host such as datetime.realtime(), or a
// ZERO-ARGUMENT clock of the statement or the transaction (date(), datetime(),
// localdatetime(), time(), localtime(), timestamp(), datetime.transaction()). The last are constant within a statement; they
// count as non-deterministic as cheap insurance for the passes that ask here.
// An argument-bearing call of one of them (date('2020-01-01'), datetime(n.ts)) is
// pure and is not rejected.
func IsNonDeterministicCall(fn *ast.FunctionInvocation) bool {
	if fn == nil {
		return false
	}
	switch kindOfCall(fn) {
	case callChanging:
		return true
	case callClock:
		return len(fn.Args) == 0
	}
	return false
}

// changesInStatement reports whether fn can give another value in the next row of a statement, for a
// pass that only changes how often, or for which rows, a condition is evaluated. Package cypher asks it
// through [planseam.ChangesInStatement].
func changesInStatement(fn *ast.FunctionInvocation) bool { return kindOfCall(fn) == callChanging }

func init() { planseam.RegisterChangesInStatement(changesInStatement) }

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
