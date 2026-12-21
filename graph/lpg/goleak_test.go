package lpg

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain dispatches to any registered subproc handler when the binary is
// re-executed as a child process (cross-process tests), then runs the
// parent's tests under the test framework: seed line, configuration check,
// and a package-level goroutine-leak check.
func TestMain(m *testing.M) {
	subproc.Dispatch()
	testfw.Main(m)
}
