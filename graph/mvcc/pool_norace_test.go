//go:build !race

package mvcc

// poolDrops reports that a sync.Pool drops some of what it gets, as it does in a race build.
const poolDrops = false
