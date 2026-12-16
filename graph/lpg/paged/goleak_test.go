package paged_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package's test binary when any goroutine outlives the
// tests: every store the tests open (rollback pool, purge, reclaimer,
// prefetcher, checkpointer, evictor, metrics publisher, schema resumer) must
// have stopped by Close.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
