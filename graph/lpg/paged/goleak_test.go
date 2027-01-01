package paged_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain runs the package's tests under the test framework: seed line,
// configuration check, and a package-level goroutine-leak check that fails
// the binary when a goroutine started during the run outlives the tests:
// every store the tests open (rollback pool, purge, reclaimer, prefetcher,
// checkpointer, evictor, metrics publisher, schema resumer) must have
// stopped by Close.
func TestMain(m *testing.M) { testfw.Main(m) }
