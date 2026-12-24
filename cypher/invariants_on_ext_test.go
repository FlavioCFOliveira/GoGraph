//go:build gograph_invariants

package cypher_test

import "testing"

// skipAllocationGate ends an allocation gate: under the tag a closed kernel cursor is
// not returned to its pool (store/kernel/invariants.go), so every read allocates one
// and the count says nothing of the code the gate guards. What a test checks of the
// results comes before the call.
func skipAllocationGate(t *testing.T) {
	t.Helper()
	t.Skip("allocation gate: under gograph_invariants a closed cursor is not recycled, so each read allocates one")
}
