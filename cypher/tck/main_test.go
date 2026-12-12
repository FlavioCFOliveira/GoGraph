package tck_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain verifies that no test in the package leaks a goroutine. The TCK
// runner opens and closes one paged store per scenario (rmp #3483), and every
// store owns background goroutines (evictor, write-back, prefetch,
// checkpointer), so a store left open, or a goroutine its Close fails to stop,
// fails the package here.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// The test driver itself occasionally leaves a tracker goroutine
		// blocked on a select. It is owned by stdlib/testing and is not a
		// leak of the code under test.
		goleak.IgnoreTopFunction("testing.tRunner.func1"),
	)
}
