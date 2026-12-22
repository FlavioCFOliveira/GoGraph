// Package exprseam lets the Cypher engine bind the variable references of an
// expression to the slots of a row layout once per plan, without the bound form
// being part of the module's public API (rmp #3348).
//
// # Why this package exists
//
// The boxed evaluator in cypher/expr resolves every variable reference by name
// on every row: expr.RowContext.Get asks expr.RowLayout.Index for the slot.
// The layout of a plan's rows is fixed once the plan is resolved, so the slot of
// every reference is known before the first row. The bound form that carries it
// is an unexported expression node of cypher/expr; exporting it, or adding a
// slot to ast.Variable, would widen the public API, which the user excluded.
// cypher/expr registers its binder here from an init function, and Go's
// internal-package rule keeps this package importable only from inside the
// module. The same reasoning motivates internal/scalarseam and
// internal/edgepropseam.
//
// # Mechanism
//
// This package cannot import cypher/expr (cypher/expr imports it), so the
// registered functions take the layout as a type parameter L, which is
// expr.RowLayout for every caller, and recover the typed function with one type
// assertion per call.
//
// # Concurrency
//
// The registrations are written once during package initialisation, before any
// goroutine of the program can call an entry point, and are read-only
// afterwards. [Bind] is safe for concurrent use. [SetIndexProbe] writes the
// layout and must not run concurrently with any use of it.
package exprseam

import (
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// bind holds the registered binder, a func(ast.Expression, *L) ast.Expression.
// Written once by [RegisterBind] during package initialisation; read-only
// afterwards.
var bind any

// RegisterBind installs fn as the binder. cypher/expr calls it once, from an
// init function. A second registration is a programming error and panics.
// RegisterBind is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterBind(fn any) {
	if bind != nil {
		panic("exprseam: RegisterBind called twice")
	}
	bind = fn
}

// Bind returns e with every variable reference the evaluator reads by name
// bound to its slot in layout. The result evaluates exactly as e does against
// every row context; against a context whose layout is layout it reads each
// bound variable without a name lookup. e is not modified: the result shares
// every subtree of e that holds no bound variable. A nil e or layout returns e.
//
// A missing registration or a mismatched layout type is a programming error
// and panics: with cypher/expr linked in, its init has always registered before
// any caller runs.
//
// Safe for concurrent use.
func Bind[L any](e ast.Expression, layout *L) ast.Expression {
	fn, ok := bind.(func(ast.Expression, *L) ast.Expression)
	if !ok {
		panic(fmt.Sprintf("exprseam: no binder registered for layout type %T", layout))
	}
	return fn(e, layout)
}

// partialNode and partialRel hold the registered markers, a func(N) N and a
// func(R) R. Written once by [RegisterPartial] during package initialisation;
// read-only afterwards.
var partialNode, partialRel any

// RegisterPartial installs the functions that mark a node and a relationship
// value as partial (rmp #3831). cypher/expr calls it once, from an init function.
// A second registration is a programming error and panics. It is not safe for
// concurrent use; it is meant for package initialisation only.
func RegisterPartial(node, rel any) {
	if partialNode != nil {
		panic("exprseam: RegisterPartial called twice")
	}
	partialNode, partialRel = node, rel
}

// PartialNode returns the function that marks a node value of type N as partial:
// reading a property its map does not hold is then an error of the evaluator and
// not null. The caller stores null under every key it looked for and did not
// find. It is a function value, resolved once, so that a caller on a per-row path
// pays no type assertion.
//
// A missing registration or a mismatched type panics.
func PartialNode[N any]() func(N) N { return partialMarker[N](partialNode) }

// PartialRel is [PartialNode] for a relationship value of type R.
func PartialRel[R any]() func(R) R { return partialMarker[R](partialRel) }

func partialMarker[T any](registered any) func(T) T {
	fn, ok := registered.(func(T) T)
	if !ok {
		panic(fmt.Sprintf("exprseam: no partial marker registered for type %T", *new(T)))
	}
	return fn
}

// indexProbe holds the registered probe setter, a func(*L, *atomic.Int64).
// Written once by [RegisterIndexProbe] during package initialisation;
// read-only afterwards.
var indexProbe any

// RegisterIndexProbe installs fn as the probe setter. cypher/expr calls it
// once, from an init function. A second registration is a programming error
// and panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterIndexProbe(fn any) {
	if indexProbe != nil {
		panic("exprseam: RegisterIndexProbe called twice")
	}
	indexProbe = fn
}

// SetIndexProbe makes every later name lookup on layout add 1 to c; a nil c
// stops the count. It is a diagnostic for tests that prove a plan reads its
// variables without a name lookup.
//
// It writes the layout: it must not run concurrently with any other use of
// layout. A missing registration or a mismatched layout type panics.
func SetIndexProbe[L any](layout *L, c *atomic.Int64) {
	fn, ok := indexProbe.(func(*L, *atomic.Int64))
	if !ok {
		panic(fmt.Sprintf("exprseam: no index probe registered for layout type %T", layout))
	}
	fn(layout, c)
}
