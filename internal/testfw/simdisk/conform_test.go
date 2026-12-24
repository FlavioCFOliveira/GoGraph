package simdisk_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// simCaps are the capabilities of the simulated disk's adapters: no symbolic
// links or permission bits in the model, and the documented fidelity limit
// that Remove of an absent path succeeds (package documentation).
var simCaps = fsconf.Caps{AbsentRemoveOK: true}

// newSimRoot returns a fresh fault-free disk and an empty directory on it.
func newSimRoot(t *testing.T, env *testfw.Env) (*simdisk.Disk, string) {
	t.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	const root = "conform"
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	return d, root
}

// TestPageFSConformance runs the data-file seam's conformance suite over
// PageFS.
func TestPageFSConformance(t *testing.T) {
	testfw.Begin(t)
	caps := simCaps
	caps.DirFS = true
	fsconf.RunPageFS(t, func(t *testing.T, env *testfw.Env) (pagefile.FS, string) {
		d, root := newSimRoot(t, env)
		return d.PageFS(), root
	}, caps)
}

// TestWALFSConformance runs the WAL seam's conformance suite over WALFS.
func TestWALFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		d, root := newSimRoot(t, env)
		return d.WALFS(), root
	}, simCaps)
}
