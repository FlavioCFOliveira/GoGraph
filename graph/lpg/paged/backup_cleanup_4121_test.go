package paged_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBackupCleanUpCutByAPowerFailure: the last fsyncs of a backup fail, one at a time, and the power fails
// while it cleans up. What is left is nothing, an unfinished copy, or a whole one.
func TestBackupCleanUpCutByAPowerFailure(t *testing.T) {
	env := testfw.Begin(t)
	n, _ := backup4045(t.Context(), t, env, 0, 0, false)
	for range 40 {
		for cut := int64(2); cut <= 8; cut++ {
			backup4045(t.Context(), t, env, n, cut, false)
			backup4045(t.Context(), t, env, n-1, cut, false)
		}
	}
}
