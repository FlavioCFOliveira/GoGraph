package community

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain runs the package under the GoGraph test framework: one printed
// master seed, reproduction lines on failure, and a package-level
// goroutine-leak check.
func TestMain(m *testing.M) { testfw.Main(m) }
