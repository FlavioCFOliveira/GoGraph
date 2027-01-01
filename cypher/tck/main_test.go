package tck_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// TestMain verifies that no test in the package leaks a goroutine. The TCK
// runner opens and closes one paged store per scenario (rmp #3483), and every
// store owns background goroutines (evictor, write-back, prefetch,
// checkpointer), so a store left open, or a goroutine its Close fails to stop,
// fails the package here.
//
// Every engine of the package also compares its kept operator trees with new builds (rmp #4194): a
// statement whose kept tree gives other rows fails.
func TestMain(m *testing.M) {
	planseam.CheckKeptTrees.Store(true)
	goleak.VerifyTestMain(m,
		// The test driver itself occasionally leaves a tracker goroutine
		// blocked on a select. It is owned by stdlib/testing and is not a
		// leak of the code under test.
		goleak.IgnoreTopFunction("testing.tRunner.func1"),
	)
}
