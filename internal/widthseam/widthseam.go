// Package widthseam lets the plan builder of the Cypher engine check, in a build with the
// tag gograph_invariants, that every physical operator emits rows of the width the plan
// gives it (rmp #4023).
//
// # Why this package exists
//
// The builder numbers the next column of a row after the last one it has given a name. An
// operator that appends more cells than the builder counted, or fewer, puts every variable
// bound later on the wrong column: the statement returns wrong values without an error.
// The check compares the two numbers for every row. It needs the wrappers of cypher/exec
// that keep an operator's optional interfaces, and exporting it from there would add to
// the public API of the module what only a test build uses. cypher/exec registers it here
// from an init function.
//
// Without the tag [Enabled] is the constant false, and the compiler drops every call.
//
// # Concurrency
//
// The registration is written once during package initialisation and is read-only
// afterwards. An operator that [Check] returns has the contract of the one it was given.
package widthseam

// check is the registered check. Written once by [Register] during package
// initialisation; read-only afterwards.
var check func(op any, width int, node string, profiled bool) any

// Register installs fn as the check. cypher/exec calls it once, from an init function of
// the tagged build. A second registration is a programming error and panics.
func Register(fn func(op any, width int, node string, profiled bool) any) {
	if check != nil {
		panic("widthseam: Register called twice")
	}
	check = fn
}

// Check returns op, an exec.Operator built for the plan node named node, with a check
// that each of its rows has width columns. The plan of a build that is not profiled shows
// no measurements of the check. It must be called only when [Enabled].
func Check(op any, width int, node string, profiled bool) any {
	return check(op, width, node, profiled)
}
