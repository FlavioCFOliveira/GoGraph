package cypher

import "testing"

// poolsRecycle reports whether a pooled cursor or row context is reused by the next
// user. Under the race detector sync.Pool drops random Puts, and under
// gograph_invariants a closed cursor is never recycled.
const poolsRecycle = !raceOn && !invariantsOn

// skipPooledAllocationGate skips an allocation bound that holds only when the
// pools recycle (sprint decision D595).
func skipPooledAllocationGate(t *testing.T) {
	t.Helper()
	if !poolsRecycle {
		t.Skip("allocation gate: this build's pools do not recycle, so cursors and row contexts are rebuilt")
	}
}
