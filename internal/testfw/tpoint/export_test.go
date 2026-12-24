//go:build gograph_testpoint

package tpoint

import "github.com/FlavioCFOliveira/GoGraph/internal/testfw"

// Validate exposes an action's construction check to the external tests.
func Validate(a Action) error { return a.validate() }

// BindYield binds a [Yield] action to env and returns its decision function,
// so the external tests can observe the decision sequence.
func BindYield(a Action, env *testfw.Env) func() bool {
	y := a.(*yield)
	y.bind(env)
	return y.decide
}
