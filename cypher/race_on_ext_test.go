//go:build race

package cypher_test

// raceOn reports whether the race detector is active. Under it sync.Pool drops
// random Puts, so pooled values are rebuilt and allocation counts inflate.
const raceOn = true
