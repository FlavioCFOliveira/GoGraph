package shapegen

import (
	"os"
	"runtime/debug"
	"testing"

	"go.uber.org/goleak"
)

// testMemoryLimit is the soft memory limit of the test binary when the
// environment sets no GOMEMLIMIT. Every fixture build allocates about
// 38 MiB that is garbage at once (the bulk builder's 16 MiB WAL buffer, the
// open store's 4 MiB WAL buffer, sort buffers); with eight parallel tests the
// default GOGC pacing let the heap, and the race detector's memory with it,
// reach 11.2 GB RSS on the trees tests alone. The limit makes the collector
// keep up: 2.7 GB RSS for 17 % more wall time (sprint 382 task 3532).
const testMemoryLimit = 1 << 30

// TestMain bounds the test binary's memory (see [testMemoryLimit]) and
// verifies no goroutine leaks at the end of the test run. Per CLAUDE.md:
// every package that spawns goroutines — and every package that may be
// embedded into one that does — must integrate go.uber.org/goleak.
func TestMain(m *testing.M) {
	if _, set := os.LookupEnv("GOMEMLIMIT"); !set {
		debug.SetMemoryLimit(testMemoryLimit)
	}
	goleak.VerifyTestMain(m)
}
