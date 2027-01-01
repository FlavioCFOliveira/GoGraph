//go:build race

package btree

// scratchRaceEnabled reports whether the race detector is active. Under it
// sync.Pool.Put drops one item in four on purpose (sync/pool.go), so a pooled
// buffer is re-allocated at random and an allocation figure is not a property
// of the code: the allocation gates skip under it.
const scratchRaceEnabled = true
