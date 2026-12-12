//go:build soak

package btree

import (
	"fmt"
	"testing"
)

// TestConcurrentStressSoak is TestConcurrentStress at soak size: about
// 20 000 operations per concurrency level, and the eviction-pressure run at
// 64 goroutines with 400 operations each (docs/test-layers.md, soak layer).
func TestConcurrentStressSoak(t *testing.T) {
	for _, sh := range stressShapes {
		for _, g := range []int{1, 8, 64, 256, 1024} {
			t.Run(fmt.Sprintf("%s/%d", sh.name, g), func(t *testing.T) {
				runStress(t, sh, g, max(20, 20000/g), harnessOpts{frames: 4096})
			})
		}
		t.Run(sh.name+"/eviction", func(t *testing.T) {
			runStress(t, sh, 64, 400, harnessOpts{frames: 160})
		})
	}
}
