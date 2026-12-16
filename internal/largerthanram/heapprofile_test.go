package largerthanram

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"testing"
)

// heapProfileEnv names the directory a run writes a heap profile to after
// each concurrency level (task 3522): unset, nothing is written.
const heapProfileEnv = "GOGRAPH_LTR_HEAPPROFILE"

// writeHeapProfile writes the in-use heap, after one collection, to
// $GOGRAPH_LTR_HEAPPROFILE/heap-<name>.pb.gz when the variable is set.
func writeHeapProfile(t *testing.T, name string) {
	t.Helper()
	dir := os.Getenv(heapProfileEnv)
	if dir == "" {
		return
	}
	runtime.GC()
	f, err := os.Create(filepath.Join(dir, "heap-"+name+".pb.gz")) //nolint:gosec // G304: the directory is the developer's own env setting in a test
	if err != nil {
		t.Errorf("heap profile: %v", err)
		return
	}
	if err := pprof.WriteHeapProfile(f); err != nil {
		t.Errorf("heap profile: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Errorf("heap profile: %v", err)
	}
}
