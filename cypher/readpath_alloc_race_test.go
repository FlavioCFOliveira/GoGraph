//go:build race

package cypher

// See readpath_alloc_norace_test.go for the measurement table.
const readPathSameLabelAllocCeiling = 25

// raceOn reports whether the race detector is active. Under it sync.Pool drops
// random Puts, so pooled values are rebuilt and allocation counts inflate.
const raceOn = true
