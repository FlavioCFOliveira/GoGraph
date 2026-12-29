package shapegen

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// testMemoryLimit is the soft memory limit of the test binary when the
// environment sets no GOMEMLIMIT. Every fixture build allocates about
// 38 MiB that is garbage at once (the bulk builder's 16 MiB WAL buffer, the
// open store's 4 MiB WAL buffer, sort buffers); with eight parallel tests the
// default GOGC pacing let the heap, and the race detector's memory with it,
// reach 11.2 GB RSS on the trees tests alone. The limit makes the collector
// keep up: 2.7 GB RSS for 17 % more wall time (sprint 382 task 3532).
const testMemoryLimit = 1 << 30

// TestMain bounds the test binary's memory (see [testMemoryLimit]) and
// verifies no goroutine leaks at the end of the test run. Per CLAUDE.md:
// every package that spawns goroutines — and every package that may be
// embedded into one that does — must integrate go.uber.org/goleak.
func TestMain(m *testing.M) {
	if _, set := os.LookupEnv("GOMEMLIMIT"); !set {
		debug.SetMemoryLimit(testMemoryLimit)
	}
	goleak.VerifyTestMain(readOnlyTestdata{m})
}

// readOnlyTestdata runs the tests and fails the package when they change a file
// under testdata without -shapegen-update: the files are tracked, and a run
// that rewrites one leaves the working tree dirty (rmp #4014).
type readOnlyTestdata struct{ m *testing.M }

// Run implements goleak.TestingM.
func (r readOnlyTestdata) Run() int {
	before, err := digestTree("testdata")
	if err != nil {
		fmt.Fprintf(os.Stderr, "shapegen: read testdata: %v\n", err)
		return 1
	}
	code := r.m.Run()
	if *updateGoldens {
		return code
	}
	after, err := digestTree("testdata")
	if err != nil {
		fmt.Fprintf(os.Stderr, "shapegen: read testdata: %v\n", err)
		return 1
	}
	if changed := changedFiles(before, after); len(changed) > 0 {
		fmt.Fprintf(os.Stderr, "shapegen: the tests wrote to testdata without -shapegen-update: %q\n", changed)
		return max(code, 1)
	}
	return code
}

// digestTree returns the content digest of every file under root, by path.
func digestTree(root string) (map[string][sha256.Size]byte, error) {
	out := map[string][sha256.Size]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // a file of this package's testdata
		out[path] = sha256.Sum256(data)
		return err
	})
	return out, err
}

// changedFiles returns, sorted, the paths added, removed or rewritten between
// two digests.
func changedFiles(before, after map[string][sha256.Size]byte) []string {
	var out []string
	for p, d := range after {
		if old, ok := before[p]; !ok || old != d {
			out = append(out, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// TestTestdataIsReadOnly checks the guard of TestMain on a directory whose
// files are rewritten, added, removed and left alone.
func TestTestdataIsReadOnly(t *testing.T) {
	env := testfw.Begin(t)
	dir := env.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	digest := func() map[string][sha256.Size]byte {
		t.Helper()
		d, err := digestTree(dir)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	write("kept", "a")
	write("rewritten", "a")
	write("removed", "a")
	before := digest()
	if got := changedFiles(before, digest()); len(got) != 0 {
		t.Fatalf("an untouched directory changed: %q", got)
	}
	write("kept", "a")
	write("rewritten", "b")
	write("added", "a")
	if err := os.Remove(filepath.Join(dir, "removed")); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "added"), filepath.Join(dir, "removed"), filepath.Join(dir, "rewritten")}
	if got := changedFiles(before, digest()); !slices.Equal(got, want) {
		t.Fatalf("changed files %q, want %q", got, want)
	}
}
