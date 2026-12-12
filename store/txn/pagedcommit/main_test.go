package pagedcommit_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the run when a test leaves a goroutine behind: every paged
// store a test opens owns goroutines (rollback pool, purge, reclaimer,
// checkpointer) that its Close must stop.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
