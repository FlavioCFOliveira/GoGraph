package storeio_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain verifies that no goroutine outlives the tests: the paged stores
// the tests open run background goroutines (evictor, purge, checkpointer,
// rollback pool), which Close must stop, and the concurrency tests start
// writer goroutines of their own.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
