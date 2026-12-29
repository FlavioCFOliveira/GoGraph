package migrate_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain dispatches the crash tests' child processes first, then runs the
// suite under goleak (testfw.Main): a migration starts and stops the paged engine's
// goroutines, and the previous engine's recovery its vacuum goroutine.
func TestMain(m *testing.M) {
	subproc.Dispatch()
	testfw.Main(m)
}
