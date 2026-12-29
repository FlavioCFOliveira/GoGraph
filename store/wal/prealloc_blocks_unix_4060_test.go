//go:build unix

package wal_test

import (
	"os"
	"syscall"
	"testing"
)

// blocks4060 returns the bytes f takes from the disk.
func blocks4060(t *testing.T, f *os.File) int64 {
	t.Helper()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat gives %T", st.Sys())
	}
	return sys.Blocks * 512
}
