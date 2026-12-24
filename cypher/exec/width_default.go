//go:build !gograph_invariants

package exec

// checksOnly reports whether op is wrapped for the row width check alone, which only a
// build with the tag gograph_invariants compiles (width_invariant.go).
func checksOnly(Operator) bool { return false }
