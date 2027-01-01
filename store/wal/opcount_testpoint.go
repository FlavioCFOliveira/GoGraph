//go:build gograph_testpoint

package wal

import "sync/atomic"

// encodedOps counts the ops that every [OpBuffer] of the process has encoded. It exists only in a build
// with the tag gograph_testpoint, for the test that a graph without a log encodes none (rmp #4219).
var encodedOps atomic.Int64

// countOp counts one encoded op.
func countOp() { encodedOps.Add(1) }

// EncodedOps returns the number of ops encoded since the process started. It exists only in a build with
// the tag gograph_testpoint. Safe for concurrent use.
func EncodedOps() int64 { return encodedOps.Load() }
