//go:build !unix

package wal_test

import (
	"os"
	"testing"
)

// blocks4060 is not reached: no system without unix calls allocates ahead.
func blocks4060(*testing.T, *os.File) int64 { return 0 }
