package relprop

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain verifies no goroutine leaks at the end of the test run, as every
// index package does.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
