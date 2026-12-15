//go:build !race

package lpg_test

// edgePropRaceEnabled reports a race-detector build, under which sync.Pool
// drops items at random and allocation counts are not stable.
const edgePropRaceEnabled = false
