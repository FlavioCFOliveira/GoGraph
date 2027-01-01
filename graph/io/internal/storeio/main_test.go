package storeio_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain verifies that no goroutine outlives the tests: the paged stores
// the tests open run background goroutines (evictor, purge, checkpointer,
// rollback pool), which Close must stop, and the concurrency tests start
// writer goroutines of their own.
func TestMain(m *testing.M) { testfw.Main(m) }
