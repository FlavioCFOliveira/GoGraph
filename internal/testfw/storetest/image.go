package storetest

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// sortedKeys returns the keys of m in ascending order, so draws over them are
// reproducible.
func sortedKeys(m map[string][]byte) []string {
	return slices.Sorted(maps.Keys(m))
}

// dumpImage writes the live image of every file of the simulated disk under a
// new testfw.Env.TempDir directory, kept because the test failed, so the
// store of a failing test can be inspected and checked offline. It does
// nothing on the operating system, whose files are already in a kept
// directory.
func (s *Store[N, W]) dumpImage() {
	if s.disk == nil {
		return
	}
	root := filepath.Join(s.env.TempDir(), "simdisk-image")
	snap := s.disk.Snapshot()
	for _, p := range sortedKeys(snap) {
		dst := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			s.t.Logf("storetest: writing the simdisk image: %v", err)
			return
		}
		if err := os.WriteFile(dst, snap[p], 0o600); err != nil {
			s.t.Logf("storetest: writing the simdisk image: %v", err)
			return
		}
	}
	s.t.Logf("storetest: simdisk image of %s (%d files) written under %s", s.dir, len(snap), root)
}
