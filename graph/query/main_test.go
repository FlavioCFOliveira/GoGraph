package query_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain verifies that no goroutine outlives the tests: the paged stores
// the StoreEngine tests open run background goroutines (evictor, purge,
// checkpointer, rollback pool), which Close must stop.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
