//go:build !race

package metrics_test

// raceEnabled reports a binary built with the race detector, which adds
// allocations to instrumented code.
const raceEnabled = false
