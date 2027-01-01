//go:build unix

package store_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// TestRepairRefusesALogItCannotCut: the segments of the log are gone or are not segments, as
// after a restore that forgot them. Nothing can be cut then: the store does not open, Verify
// reports it, and Repair refuses and creates nothing. It panicked when wal.d was missing.
func TestRepairRefusesALogItCannotCut(t *testing.T) {
	for name, do := range map[string]func(segment string) error{
		"wal.d missing":       func(s string) error { return os.RemoveAll(filepath.Dir(s)) },
		"wal.d empty":         os.Remove,
		"segment of 0 bytes":  func(s string) error { return os.Truncate(s, 0) },
		"segment of 10 bytes": func(s string) error { return os.Truncate(s, 10) },
		"segment of another number": func(s string) error {
			return os.Rename(s, filepath.Join(filepath.Dir(s), "0000000000000002.wal"))
		},
		"second segment is junk": func(s string) error {
			return os.WriteFile(filepath.Join(filepath.Dir(s), "0000000000000002.wal"), []byte(strings.Repeat("x", 5000)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "s")
			if err := errors.Join(write4125(t.Context(), dir), do(filepath.Join(dir, segment4125))); err != nil {
				t.Fatal(err)
			}
			to := dir + "-repaired"
			if _, err := check.Repair(t.Context(), dir, to, check.RepairOptions{CutLog: true}); !errors.Is(err, check.ErrNotRepairable) {
				t.Errorf("Repair: %v, want ErrNotRepairable", err)
			}
			if _, err := os.Stat(to); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Repair left something: %v", err)
			}
			if rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{}); err == nil && rep.OK() {
				t.Error("Verify finds nothing")
			}
			if err := write4125(t.Context(), dir); err == nil {
				t.Error("the store opens")
			}
		})
	}
}
