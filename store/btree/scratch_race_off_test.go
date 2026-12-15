//go:build !race

package btree

// scratchRaceEnabled reports whether the race detector is active; see scratch_race_on_test.go.
const scratchRaceEnabled = false
