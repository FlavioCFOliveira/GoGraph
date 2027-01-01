package metrics

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the run if any goroutine outlives the tests: the package
// spawns the Publisher goroutine, which must exit on Close (CLAUDE.md "No
// goroutine leaks"; sprint 382 task 3489).
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
