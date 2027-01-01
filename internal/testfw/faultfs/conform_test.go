package faultfs_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// The wrappers with a zero Config (no rate, quota, rule or platform trait)
// must be transparent: each runs the seam's conformance suite over simdisk
// and over the operating system, with the backend's capabilities. OSWALFS,
// which stands for store/wal's unexported operating-system backend, runs the
// WAL suite unwrapped too. Every handle the suite opens must be closed at
// test end (Controller.OpenHandles; not CheckClosed, whose use-after-close
// violation the suite's "closed" subtest provokes on purpose).

// controller returns a transparent Controller checked for open handles at
// test end.
func controller(t *testing.T, env *testfw.Env) *faultfs.Controller {
	t.Helper()
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	t.Cleanup(func() {
		for _, h := range c.OpenHandles() {
			t.Errorf("handle left open by the suite: %s, opened at\n%s", h.Path, h.Stack)
		}
	})
	return c
}

// simConformRoot returns a fresh fault-free disk and an empty directory on it.
func simConformRoot(t *testing.T, env *testfw.Env) (*simdisk.Disk, string) {
	t.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	const root = "conform"
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatalf("simdisk MkdirAll: %v", err)
	}
	return d, root
}

func TestPageFSConformanceSimdisk(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunPageFS(t, func(t *testing.T, env *testfw.Env) (pagefile.FS, string) {
		d, root := simConformRoot(t, env)
		return controller(t, env).PageFS(d.PageFS()), root
	}, fsconf.Caps{DirFS: true, AbsentRemoveOK: true})
}

func TestPageFSConformanceOS(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunPageFS(t, func(t *testing.T, env *testfw.Env) (pagefile.FS, string) {
		return controller(t, env).PageFS(pagefile.NewOSFS(nil)), env.TempDir()
	}, fsconf.Caps{Symlinks: true, PermissionBits: true, DirFS: true})
}

func TestWALFSConformanceSimdisk(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		d, root := simConformRoot(t, env)
		return controller(t, env).WALFS(d.WALFS()), root
	}, fsconf.Caps{AbsentRemoveOK: true})
}

func TestWALFSConformanceOS(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		return controller(t, env).WALFS(faultfs.OSWALFS{}), env.TempDir()
	}, fsconf.Caps{PermissionBits: true})
}

func TestOSWALFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(_ *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		return faultfs.OSWALFS{}, env.TempDir()
	}, fsconf.Caps{PermissionBits: true})
}
