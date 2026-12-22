package crash_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func init() { subproc.Register(killChildMode, runKillChild) }

// TestMain dispatches a child process started by TestKillLoop to its handler
// before the framework starts; in the parent Dispatch returns at once.
func TestMain(m *testing.M) {
	subproc.Dispatch()
	testfw.Main(m)
}
