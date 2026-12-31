//go:build gograph_testpoint

package btree

import "sync/atomic"

// descents counts the descents from the root of each system tree, by tree id, over all stores of the
// process. It exists only in a build with the tag gograph_testpoint, for the tests that check how
// often a write searches a tree (rmp #4224).
var descents [FirstUserTree]atomic.Int64

// countDescent counts one descent in the tree id.
func countDescent(id uint32) {
	if id < uint32(len(descents)) {
		descents[id].Add(1)
	}
}

// Descents returns the number of descents in the system tree id since the process started. It exists only in
// a build with the tag gograph_testpoint. Safe for concurrent use.
func Descents(id uint32) int64 { return descents[id].Load() }
