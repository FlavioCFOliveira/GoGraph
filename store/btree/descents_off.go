//go:build !gograph_testpoint

package btree

// countDescent does nothing in this build, and costs nothing: it is inlined away. See
// descents_testpoint.go.
func countDescent(uint32) {}
