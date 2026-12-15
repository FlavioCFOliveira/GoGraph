package legacystore_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// TestMain verifies no goroutine leaks at the end of the test run: an opened
// legacy store owns the old engine's vacuum goroutine and the WAL, which Close
// must release.
//
// subproc.Dispatch runs first so a child process spawned by the crash-cycle
// test in legacystore_test.go runs its registered handler and exits before the
// test framework initialises; in the parent it is a no-op.
func TestMain(m *testing.M) {
	subproc.Dispatch()
	goleak.VerifyTestMain(m)
}
