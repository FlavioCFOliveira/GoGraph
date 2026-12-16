package migrate_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// TestMain dispatches the crash tests' child processes first, then runs the
// suite under goleak: a migration starts and stops the paged engine's
// goroutines, and the previous engine's recovery its vacuum goroutine.
func TestMain(m *testing.M) {
	subproc.Dispatch()
	goleak.VerifyTestMain(m)
}
