//go:build !gograph_testpoint

package wal

// countOp does nothing in this build, and costs nothing: it is inlined away. See
// opcount_testpoint.go.
func countOp() {}
