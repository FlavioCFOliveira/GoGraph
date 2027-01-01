//go:build race

package cyclicjoin_test

// raceEnabled reports whether the race detector is active. Under it
// sync.Pool.Put drops one item in four on purpose (sync/pool.go), so pooled
// per-row units are re-allocated at random and an allocation count is not a
// property of the executed plan: the allocation gates skip under it.
const raceEnabled = true
