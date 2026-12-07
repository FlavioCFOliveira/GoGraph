//go:build soak || nightly

package execution_test

import "testing"

// loadtestBlocks is the shipped load test's blocks per level.
const loadtestBlocks = 1024

// TestLoadTestScriptFull runs the shipped load test unedited, 1024 blocks per
// level, so every worker of the 1024-goroutine level runs a block. It is the
// full-size form of TestLoadTestScript, which proves the same properties at
// shortBlocks in the short layer.
func TestLoadTestScriptFull(t *testing.T) {
	t.Parallel()
	checkLoadTest(t, loadtestScript, loadtestBlocks)
}
