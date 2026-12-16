package undo_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the run when a test leaves a goroutine behind: the paged
// stores the purge tests open own goroutines (purge, rollback pool,
// reclaimer, checkpointer) that their Close must stop.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
