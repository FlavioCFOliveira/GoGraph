package pagecache

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the run if any goroutine outlives the tests: the evictor,
// write-back and prefetch goroutines must all exit on Close (CLAUDE.md
// "No goroutine leaks").
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
