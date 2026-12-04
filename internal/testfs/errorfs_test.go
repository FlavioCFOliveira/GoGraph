package testfs_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
)

// TestFS_RuleFiresAtTheChosenOccurrence: a rule lets Skip matching operations
// through, fires on the next Times, and ignores operations of other kinds and
// other paths — so the fault lands on one chosen operation.
func TestFS_RuleFiresAtTheChosenOccurrence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	fs := testfs.NewFS(testfs.FSOptions{}, testfs.Rule{
		Ops:   testfs.Ops(testfs.OpSync),
		Path:  testfs.PathIs(target),
		Skip:  2,
		Times: 1,
		Err:   testfs.ErrInjected,
	})
	defer func() { _ = fs.Close() }()
	other, err := fs.OpenFile(filepath.Join(dir, "other"), os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	f, err := fs.OpenFile(target, os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for range 5 {
		if err := other.Sync(); err != nil {
			t.Fatalf("a sync of another path failed: %v", err)
		}
	}
	got := make([]bool, 0, 5)
	for range 5 {
		got = append(got, f.Sync() != nil)
	}
	if want := []bool{false, false, true, false, false}; !slices.Equal(got, want) {
		t.Fatalf("sync failures = %v, want %v", got, want)
	}
	if inj := fs.Injected(); len(inj) != 1 || inj[0] != (testfs.Op{Kind: testfs.OpSync, Path: target}) {
		t.Fatalf("Injected = %v, want one sync of %s", inj, target)
	}
}

// TestFS_ErrorsAndShortWrite: an injected error is returned unchanged and the
// operation does not run; a short write persists exactly ShortWrite bytes.
func TestFS_ErrorsAndShortWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fs := testfs.NewFS(testfs.FSOptions{},
		testfs.Rule{Ops: testfs.Ops(testfs.OpCreate), Path: testfs.PathBase("nocreate*"), Err: syscall.ENOSPC},
		testfs.Rule{Ops: testfs.Ops(testfs.OpRename, testfs.OpDirSync), Err: testfs.ErrInjected},
		testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathBase("short"), ShortWrite: 3, Err: syscall.EIO},
	)
	defer func() { _ = fs.Close() }()

	if _, err := fs.OpenFile(filepath.Join(dir, "nocreate1"), os.O_RDWR|os.O_CREATE); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("create = %v, want ENOSPC", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nocreate1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed create left a file: %v", err)
	}
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fs.Rename(src, filepath.Join(dir, "dst")); !errors.Is(err, testfs.ErrInjected) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("rename = %v, want ErrInjected wrapping EIO", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("a failed rename moved the file: %v", err)
	}
	if err := fs.ParentDirSync(src); !errors.Is(err, testfs.ErrInjected) {
		t.Fatalf("dir sync = %v, want ErrInjected", err)
	}
	f, err := fs.OpenFile(filepath.Join(dir, "short"), os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	n, err := f.Write([]byte("abcdef"))
	if n != 3 || !errors.Is(err, syscall.EIO) {
		t.Fatalf("short write = %d, %v; want 3, EIO", n, err)
	}
	_ = f.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, "short")); string(b) != "abc" { //nolint:gosec // test path
		t.Fatalf("file holds %q after the short write, want %q", b, "abc")
	}
	fs.Disarm()
	if err := fs.Rename(src, filepath.Join(dir, "dst")); err != nil {
		t.Fatalf("rename after Disarm: %v", err)
	}
}

// TestFS_StallDetection: an operation blocked past the stall threshold is
// reported to OnStall while it is still in flight, then fails with a
// *StallError that unwraps to the operation's own (nil) result. The ordering is
// enforced, not timed: the injected rule blocks the sync on a channel that only
// the OnStall report (or a failing watchdog) closes. Operations that start
// while the threshold is 0 are never stall candidates, and Close stops the
// monitor (goleak).
func TestFS_StallDetection(t *testing.T) {
	t.Parallel()
	const (
		threshold = 20 * time.Millisecond
		watchdog  = 30 * time.Second
	)
	var (
		reports  atomic.Int32
		timedOut atomic.Bool
		once     sync.Once
	)
	release := make(chan struct{})
	fs := testfs.NewFS(testfs.FSOptions{
		OnStall: func(op testfs.Op, d time.Duration) {
			reports.Add(1)
			if op.Kind == testfs.OpSync && d > threshold {
				once.Do(func() { close(release) })
			}
		},
	})
	defer func() { _ = fs.Close() }()
	path := filepath.Join(t.TempDir(), "f")
	f, err := fs.OpenFile(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		t.Fatalf("a sync before detection was armed failed: %v", err)
	}
	fs.SetStallThreshold(threshold, testfs.Ops(testfs.OpSync))
	fs.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpSync), Block: release, Times: 1})
	timer := time.AfterFunc(watchdog, func() {
		timedOut.Store(true)
		once.Do(func() { close(release) })
	})
	err = f.Sync()
	timer.Stop()
	if timedOut.Load() {
		t.Fatalf("the monitor did not report the blocked sync within %s", watchdog)
	}
	var se *testfs.StallError
	if !errors.As(err, &se) || !errors.Is(err, testfs.ErrStalled) || se.Err != nil ||
		se.Duration <= threshold || se.Op != (testfs.Op{Kind: testfs.OpSync, Path: path}) {
		t.Fatalf("stalled sync = %v, want a *StallError on the sync longer than %s with a nil cause", err, threshold)
	}
	if got := reports.Load(); got != 1 {
		t.Fatalf("OnStall reported %d stalls, want exactly the blocked sync", got)
	}
	fs.SetStallThreshold(0, 0)
	if err := f.Sync(); err != nil {
		t.Fatalf("a sync after detection was disarmed failed: %v", err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
