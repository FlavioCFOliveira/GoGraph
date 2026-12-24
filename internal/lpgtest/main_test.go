package lpgtest_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain runs the package's tests under the test framework: seed line,
// configuration check and package-level goroutine-leak check.
func TestMain(m *testing.M) { testfw.Main(m) }
