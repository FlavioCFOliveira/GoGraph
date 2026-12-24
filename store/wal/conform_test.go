package wal_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/walconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestConformance runs the walconf WAL suite over the crash-simulating
// in-memory disk and over the operating-system filesystem (the RAM drive
// when TMPDIR points at it).
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	t.Run("simdisk", func(t *testing.T) {
		testfw.Begin(t)
		walconf.Run(t, func(_ *testing.T, env *testfw.Env) *walconf.Target {
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			var incarnation func() *walconf.Target
			incarnation = func() *walconf.Target {
				return &walconf.Target{FS: d.WALFS(), LogFS: d.LogFS(), Dir: "store", Crash: func() *walconf.Target {
					d.CrashHost()
					return incarnation()
				}}
			}
			return incarnation()
		})
	})
	t.Run("os", func(t *testing.T) {
		testfw.Begin(t)
		walconf.Run(t, func(_ *testing.T, env *testfw.Env) *walconf.Target {
			return &walconf.Target{FS: faultfs.OSWALFS{}, LogFS: osLogFS{}, Dir: filepath.ToSlash(env.TempDir()), Locate: waltest.LocateFrames}
		})
	})
}

// TestOSWALFSConformance runs the fsconf WAL filesystem suite over the
// production OS backend, which creates files 0600 and directories 0700 and,
// where the platform has O_NOFOLLOW, refuses a symlinked final component.
func TestOSWALFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(_ *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		return wal.OSWALFSForTest(), filepath.ToSlash(env.TempDir())
	}, fsconf.Caps{PermissionBits: true, Symlinks: wal.NoFollowForTest})
}

// osLogFS is the wal.LogFS of the operating system.
type osLogFS struct{}

func (osLogFS) Open(path string) (io.ReadCloser, error) { return os.Open(path) } //nolint:gosec // G304: test paths under the test's own temporary directory.

func (osLogFS) ReadDir(dir string) ([]string, error) { return faultfs.OSWALFS{}.ReadDir(dir) }
