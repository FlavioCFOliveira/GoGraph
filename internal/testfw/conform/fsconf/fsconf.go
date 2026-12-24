package fsconf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Caps declares the optional parts of a seam's contract an implementation
// honours. The zero value claims none of them.
type Caps struct {
	// Symlinks: OpenFile refuses a symlinked final path component. The
	// factory's root must be an operating-system directory (the suite plants
	// the link with os.Symlink).
	Symlinks bool
	// PermissionBits: files are created with mode 0600 and directories with
	// mode 0700. The factory's root must be an operating-system directory
	// (the suite reads the modes with os.Stat).
	PermissionBits bool
	// DirFS: the pagefile.FS also implements pagefile.DirFS. RunPageFS only.
	DirFS bool
	// AbsentRemoveOK declares the one documented deviation the suite
	// accepts: Remove of an absent path returns nil instead of an error
	// satisfying errors.Is(err, fs.ErrNotExist) (internal/testfw/simdisk,
	// whose package documentation lists it among its fidelity limits).
	AbsentRemoveOK bool
}

// PageFSFactory returns a fresh pagefile.FS and an existing, empty root
// directory on it, both valid until the test ends.
type PageFSFactory func(t *testing.T, env *testfw.Env) (pagefile.FS, string)

// WALFSFactory returns a fresh WAL filesystem and an existing, empty root
// directory on it, both valid until the test ends.
type WALFSFactory func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string)

// workers is the goroutine count of the concurrency subtests.
const workers = 8

// RunPageFS runs the pagefile.FS contract tests, one subtest each, against
// the filesystems newFS returns.
func RunPageFS(t *testing.T, newFS PageFSFactory, caps Caps) {
	t.Helper()
	run := func(name string, fn func(t *testing.T, env *testfw.Env, fsys pagefile.FS, root string)) {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			fsys, root := newFS(t, env)
			fn(t, env, fsys, root)
		})
	}
	run("open-excl", pageOpenExcl)
	run("open-missing", pageOpenMissing)
	if caps.Symlinks {
		run("symlink", pageSymlink)
	}
	if caps.PermissionBits {
		run("permissions", pagePermissions)
	}
	run("read-write-at", pageReadWriteAt)
	run("truncate", pageTruncate)
	run("rename-replaces", pageRenameReplaces)
	run("rename-missing", func(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
		renameMissing(t, fsys.Rename, root)
	})
	run("remove", func(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
		pageRemove(t, fsys, root, caps)
	})
	run("sync-dir", pageSyncDir)
	run("mkdirall-idempotent", pageMkdirAll)
	run("concurrent", pageConcurrent)
	run("closed", pageClosed)
	if caps.DirFS {
		run("dirfs", pageDirFS)
	}
}

// RunWALFS runs the WAL filesystem contract tests, one subtest each, against
// the filesystems newFS returns.
func RunWALFS(t *testing.T, newFS WALFSFactory, caps Caps) {
	t.Helper()
	run := func(name string, fn func(t *testing.T, env *testfw.Env, fsys faultfs.WALBackend, root string)) {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			fsys, root := newFS(t, env)
			fn(t, env, fsys, root)
		})
	}
	run("open-excl", walOpenExcl)
	run("open-missing", walOpenMissing)
	if caps.Symlinks {
		run("symlink", walSymlink)
	}
	if caps.PermissionBits {
		run("permissions", walPermissions)
	}
	run("round-trip", walRoundTrip)
	run("rename-replaces", walRenameReplaces)
	run("rename-missing", func(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
		renameMissing(t, fsys.Rename, root)
	})
	run("remove", func(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
		walRemove(t, fsys, root, caps)
	})
	run("parent-dir-sync", walParentDirSync)
	run("readdir", walReadDir)
	run("mkdirall-idempotent", walMkdirAll)
	run("concurrent", walConcurrent)
	run("closed", walClosed)
}

// ---- shared helpers ----

// offset draws a file offset biased around page boundaries.
func offset(r *rand.Rand) int64 {
	ps := int64(pagefile.PageSize)
	switch r.IntN(3) {
	case 0:
		return r.Int64N(3 * ps)
	case 1:
		return max(0, r.Int64N(4)*ps+r.Int64N(17)-8)
	default:
		return r.Int64N(4) * ps
	}
}

// length draws a transfer length, at least 1, biased around the page size.
func length(r *rand.Rand) int {
	switch r.IntN(3) {
	case 0:
		return 1 + r.IntN(64)
	case 1:
		return pagefile.PageSize + r.IntN(17) - 8
	default:
		return 1 + r.IntN(2*pagefile.PageSize)
	}
}

// randBytes returns n random bytes.
func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	var w [8]byte
	for i := 0; i < n; i += len(w) {
		binary.LittleEndian.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}
	return b
}

// writeModel applies a write of p at off to model, zero-filling any gap.
func writeModel(model, p []byte, off int64) []byte {
	end := int(off) + len(p)
	if end > len(model) {
		model = append(model, make([]byte, end-len(model))...)
	}
	copy(model[off:], p)
	return model
}

// renameMissing checks that renaming a missing path fails with fs.ErrNotExist.
func renameMissing(t *testing.T, rename func(oldPath, newPath string) error, root string) {
	t.Helper()
	err := rename(filepath.Join(root, "missing"), filepath.Join(root, "target"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Rename of a missing path: error %v, want fs.ErrNotExist", err)
	}
}

// checkMode checks the permission bits of path on the operating system.
func checkMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("os.Stat %s: %v", path, err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s has mode %v, want %v", path, got, want)
	}
}

// ---- pagefile.FS ----

// createPage creates the data file path with O_EXCL.
func createPage(t *testing.T, fsys pagefile.FS, path string) pagefile.File {
	t.Helper()
	f, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, pagefile.Buffered)
	if err != nil {
		t.Fatalf("OpenFile(%s, O_CREATE|O_EXCL|O_RDWR): %v", path, err)
	}
	return f
}

// closePage closes f and fails t on error.
func closePage(t *testing.T, f pagefile.File) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// readPage returns the whole content of the data file path.
func readPage(t *testing.T, fsys pagefile.FS, path string) []byte {
	t.Helper()
	f, err := fsys.OpenFile(path, os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		t.Fatalf("OpenFile(%s, O_RDONLY): %v", path, err)
	}
	defer closePage(t, f)
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	b := make([]byte, fi.Size())
	if n, err := f.ReadAt(b, 0); n != len(b) || (err != nil && !errors.Is(err, io.EOF)) {
		t.Fatalf("ReadAt(%d bytes, 0) of %s = %d, %v", len(b), path, n, err)
	}
	return b
}

// writePage writes p at off and fails t unless the whole of p is written.
func writePage(t *testing.T, f pagefile.File, p []byte, off int64) {
	t.Helper()
	if n, err := f.WriteAt(p, off); n != len(p) || err != nil {
		t.Fatalf("WriteAt(%d bytes, %d) = %d, %v", len(p), off, n, err)
	}
}

// checkReadAt reads n bytes at off and compares them, the count and the
// io.ReaderAt end-of-file contract against model.
func checkReadAt(t *testing.T, f pagefile.File, model []byte, off int64, n int, what string) {
	t.Helper()
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, off)
	want := 0
	if off < int64(len(model)) {
		want = min(n, len(model)-int(off))
	}
	if got != want {
		t.Fatalf("%s: ReadAt(%d bytes, %d) of a %d-byte file read %d bytes (error %v), want %d", what, n, off, len(model), got, err, want)
	}
	if got < n && !errors.Is(err, io.EOF) {
		t.Fatalf("%s: short ReadAt(%d bytes, %d) of a %d-byte file: error %v, want io.EOF", what, n, off, len(model), err)
	}
	if got == n && err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("%s: full ReadAt(%d bytes, %d): error %v", what, n, off, err)
	}
	if want > 0 && !bytes.Equal(buf[:got], model[off:off+int64(got)]) {
		t.Fatalf("%s: ReadAt(%d bytes, %d) returned bytes that differ from what was written", what, n, off)
	}
}

// checkSize checks f's Stat size.
func checkSize(t *testing.T, f pagefile.File, want int64, what string) {
	t.Helper()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("%s: Stat: %v", what, err)
	}
	if fi.Size() != want {
		t.Fatalf("%s: Stat size %d, want %d", what, fi.Size(), want)
	}
}

func pageOpenExcl(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	path := filepath.Join(root, "excl")
	closePage(t, createPage(t, fsys, path))
	f, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, pagefile.Buffered)
	if err == nil {
		_ = f.Close() // the missing error is the failure reported
	}
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("OpenFile(existing, O_CREATE|O_EXCL): error %v, want fs.ErrExist", err)
	}
}

func pageOpenMissing(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	for _, flag := range []int{os.O_RDONLY, os.O_RDWR} {
		f, err := fsys.OpenFile(filepath.Join(root, "missing"), flag, pagefile.Buffered)
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("OpenFile(missing, %#x): error %v, want fs.ErrNotExist", flag, err)
		}
	}
}

func pageSymlink(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	target := filepath.Join(root, "target")
	closePage(t, createPage(t, fsys, target))
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}
	for _, flag := range []int{os.O_RDWR, os.O_CREATE | os.O_RDWR} {
		f, err := fsys.OpenFile(link, flag, pagefile.Buffered)
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
			t.Fatalf("OpenFile(symlink, %#x) succeeded, want a refusal of the symlinked final component", flag)
		}
	}
}

func pagePermissions(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	path := filepath.Join(root, "file")
	closePage(t, createPage(t, fsys, path))
	checkMode(t, path, 0o600)
	dir := filepath.Join(root, "a", "b")
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	checkMode(t, filepath.Join(root, "a"), 0o700)
	checkMode(t, dir, 0o700)
}

func pageReadWriteAt(t *testing.T, env *testfw.Env, fsys pagefile.FS, root string) {
	r := env.Rand()
	f := createPage(t, fsys, filepath.Join(root, "rw"))
	defer closePage(t, f)
	var model []byte
	checkReadAt(t, f, model, 0, 1, "empty file")
	for i := range testfw.AtLeast(r, 8) {
		p := randBytes(r, length(r))
		off := offset(r)
		writePage(t, f, p, off)
		model = writeModel(model, p, off)
		what := fmt.Sprintf("after write %d (%d bytes at %d)", i, len(p), off)
		checkSize(t, f, int64(len(model)), what)
		for range 4 {
			checkReadAt(t, f, model, offset(r), length(r), what)
		}
	}
	checkReadAt(t, f, model, int64(len(model)), 1, "read at end of file")
	checkReadAt(t, f, model, int64(len(model))+int64(pagefile.PageSize), 8, "read past end of file")
	checkReadAt(t, f, model, 0, len(model), "whole file")
}

func pageTruncate(t *testing.T, env *testfw.Env, fsys pagefile.FS, root string) {
	r := env.Rand()
	f := createPage(t, fsys, filepath.Join(root, "trunc"))
	defer closePage(t, f)
	model := randBytes(r, length(r))
	writePage(t, f, model, 0)
	grow := int64(len(model)) + 1 + r.Int64N(2*int64(pagefile.PageSize))
	if err := f.Truncate(grow); err != nil {
		t.Fatalf("Truncate(%d) growing: %v", grow, err)
	}
	model = append(model, make([]byte, grow-int64(len(model)))...)
	checkSize(t, f, grow, "after growing Truncate")
	checkReadAt(t, f, model, 0, len(model), "after growing Truncate")
	shrink := r.Int64N(grow)
	if err := f.Truncate(shrink); err != nil {
		t.Fatalf("Truncate(%d) shrinking: %v", shrink, err)
	}
	model = model[:shrink]
	checkSize(t, f, shrink, "after shrinking Truncate")
	checkReadAt(t, f, model, 0, int(grow), "after shrinking Truncate")
	// Growing again exposes zeros, never the bytes the shrink cut off.
	if err := f.Truncate(grow); err != nil {
		t.Fatalf("Truncate(%d) regrowing: %v", grow, err)
	}
	model = append(model, make([]byte, grow-shrink)...)
	checkReadAt(t, f, model, 0, len(model), "after regrowing Truncate")
}

func pageRenameReplaces(t *testing.T, env *testfw.Env, fsys pagefile.FS, root string) {
	r := env.Rand()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	a, b := randBytes(r, length(r)), randBytes(r, length(r))
	for _, w := range []struct {
		path string
		data []byte
	}{{src, a}, {dst, b}} {
		f := createPage(t, fsys, w.path)
		writePage(t, f, w.data, 0)
		closePage(t, f)
	}
	if err := fsys.Rename(src, dst); err != nil {
		t.Fatalf("Rename onto an existing file: %v", err)
	}
	if got := readPage(t, fsys, dst); !bytes.Equal(got, a) {
		t.Fatalf("after Rename the target holds %d bytes that are not the source's %d", len(got), len(a))
	}
	f, err := fsys.OpenFile(src, os.O_RDONLY, pagefile.Buffered)
	if err == nil {
		_ = f.Close() // the missing error is the failure reported
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenFile of the renamed source: error %v, want fs.ErrNotExist", err)
	}
}

func pageRemove(t *testing.T, fsys pagefile.FS, root string, caps Caps) {
	path := filepath.Join(root, "file")
	closePage(t, createPage(t, fsys, path))
	if err := fsys.Remove(path); err != nil {
		t.Fatalf("Remove of a file: %v", err)
	}
	if f, err := fsys.OpenFile(path, os.O_RDONLY, pagefile.Buffered); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
		}
		t.Fatalf("OpenFile after Remove: error %v, want fs.ErrNotExist", err)
	}
	dir := filepath.Join(root, "empty")
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := fsys.Remove(dir); err != nil {
		t.Fatalf("Remove of an empty directory: %v", err)
	}
	checkAbsentRemove(t, fsys.Remove(filepath.Join(root, "missing")), caps)
}

// checkAbsentRemove checks the result of a Remove of an absent path.
func checkAbsentRemove(t *testing.T, err error, caps Caps) {
	t.Helper()
	switch {
	case caps.AbsentRemoveOK && err != nil && !errors.Is(err, fs.ErrNotExist):
		t.Fatalf("Remove of a missing path: error %v, want nil or fs.ErrNotExist", err)
	case !caps.AbsentRemoveOK && !errors.Is(err, fs.ErrNotExist):
		t.Fatalf("Remove of a missing path: error %v, want fs.ErrNotExist", err)
	}
}

func pageSyncDir(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	closePage(t, createPage(t, fsys, filepath.Join(root, "file")))
	if err := fsys.SyncDir(root); err != nil {
		t.Fatalf("SyncDir(root): %v", err)
	}
	sub := filepath.Join(root, "sub")
	if err := fsys.MkdirAll(sub); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := fsys.SyncDir(sub); err != nil {
		t.Fatalf("SyncDir(new directory): %v", err)
	}
}

func pageMkdirAll(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	dir := filepath.Join(root, "x", "y", "z")
	for i := range 2 {
		if err := fsys.MkdirAll(dir); err != nil {
			t.Fatalf("MkdirAll call %d: %v", i+1, err)
		}
	}
	closePage(t, createPage(t, fsys, filepath.Join(dir, "file")))
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll of a populated directory: %v", err)
	}
}

func pageConcurrent(t *testing.T, env *testfw.Env, fsys pagefile.FS, root string) {
	f := createPage(t, fsys, filepath.Join(root, "shared"))
	defer closePage(t, f)
	region := int64(pagefile.PageSize + 512) // straddles page boundaries
	rngs := make([]*rand.Rand, workers)
	for i := range rngs {
		rngs[i] = env.Fork()
	}
	want := make([][]byte, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			r := rngs[w]
			base := int64(w) * region
			data := make([]byte, region)
			for range 16 {
				off := r.Int64N(region)
				n := 1 + r.Int64N(region-off)
				p := randBytes(r, int(n))
				if k, err := f.WriteAt(p, base+off); k != len(p) || err != nil {
					errs[w] = fmt.Errorf("worker %d: WriteAt(%d bytes, %d) = %d, %w", w, len(p), base+off, k, err)
					return
				}
				copy(data[off:], p)
				got := make([]byte, n)
				if k, err := f.ReadAt(got, base+off); k != len(got) || (err != nil && !errors.Is(err, io.EOF)) {
					errs[w] = fmt.Errorf("worker %d: ReadAt(%d bytes, %d) = %d, %w", w, len(got), base+off, k, err)
					return
				}
				if !bytes.Equal(got, p) {
					errs[w] = fmt.Errorf("worker %d: ReadAt(%d bytes, %d) differs from the bytes just written", w, n, base+off)
					return
				}
			}
			want[w] = data
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	for w, data := range want {
		got := make([]byte, region)
		base := int64(w) * region
		// Only the last region can end before the file does, short of a write
		// reaching its end.
		if k, err := f.ReadAt(got, base); k != len(got) && (w != workers-1 || !errors.Is(err, io.EOF)) {
			t.Fatalf("final ReadAt of region %d = %d, %v", w, k, err)
		}
		// Bytes a worker never wrote read back as zeros, as data does.
		if !bytes.Equal(got, data) {
			t.Fatalf("region %d holds bytes another goroutine's writes changed", w)
		}
	}
}

func pageClosed(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	f := createPage(t, fsys, filepath.Join(root, "closed"))
	writePage(t, f, []byte("data"), 0)
	closePage(t, f)
	// Sync is not checked: the in-memory mode's no-sync file answers every
	// Sync with nil by design (graph/lpg/paged/nosync.go).
	if _, err := f.ReadAt(make([]byte, 4), 0); err == nil {
		t.Fatal("ReadAt after Close succeeded")
	}
	if _, err := f.WriteAt([]byte("x"), 0); err == nil {
		t.Fatal("WriteAt after Close succeeded")
	}
	if err := f.Truncate(0); err == nil {
		t.Fatal("Truncate after Close succeeded")
	}
	if _, err := f.Stat(); err == nil {
		t.Fatal("Stat after Close succeeded")
	}
}

func pageDirFS(t *testing.T, _ *testfw.Env, fsys pagefile.FS, root string) {
	d, ok := fsys.(pagefile.DirFS)
	if !ok {
		t.Fatalf("%T declares Caps.DirFS but does not implement pagefile.DirFS", fsys)
	}
	dir := filepath.Join(root, "d")
	if err := fsys.MkdirAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, name := range []string{"c", "a", "b"} {
		closePage(t, createPage(t, fsys, filepath.Join(dir, name)))
	}
	closePage(t, createPage(t, fsys, filepath.Join(dir, "sub", "deep")))
	names, err := d.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if want := []string{"a", "b", "c", "sub"}; !slices.Equal(names, want) {
		t.Fatalf("ReadDir = %v, want %v (sorted)", names, want)
	}
	if _, err := d.ReadDir(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir of a missing directory: error %v, want fs.ErrNotExist", err)
	}
	if _, err := d.ReadDir(filepath.Join(dir, "a")); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("ReadDir of a file: error %v, want syscall.ENOTDIR", err)
	}
	if err := d.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := d.ReadDir(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir after RemoveAll: error %v, want fs.ErrNotExist", err)
	}
	if f, err := fsys.OpenFile(filepath.Join(dir, "sub", "deep"), os.O_RDONLY, pagefile.Buffered); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
		}
		t.Fatalf("OpenFile under a removed tree: error %v, want fs.ErrNotExist", err)
	}
	if err := d.RemoveAll(filepath.Join(root, "missing")); err != nil {
		t.Fatalf("RemoveAll of a missing path: %v, want nil", err)
	}
}

// ---- WAL filesystem ----

// createWAL creates the WAL file path with O_EXCL.
func createWAL(t *testing.T, fsys faultfs.WALBackend, path string) wal.WALFile {
	t.Helper()
	f, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFile(%s, O_CREATE|O_EXCL|O_RDWR): %v", path, err)
	}
	return f
}

// closeWAL closes f and fails t on error.
func closeWAL(t *testing.T, f wal.WALFile) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// writeWAL writes p and fails t unless the whole of p is written.
func writeWAL(t *testing.T, f wal.WALFile, p []byte) {
	t.Helper()
	if n, err := f.Write(p); n != len(p) || err != nil {
		t.Fatalf("Write(%d bytes) = %d, %v", len(p), n, err)
	}
}

// readWAL returns the whole content of the WAL file path.
func readWAL(t *testing.T, fsys faultfs.WALBackend, path string) []byte {
	t.Helper()
	f, err := fsys.OpenFile(path, os.O_RDONLY)
	if err != nil {
		t.Fatalf("OpenFile(%s, O_RDONLY): %v", path, err)
	}
	defer closeWAL(t, f)
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func walOpenExcl(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	path := filepath.Join(root, "excl")
	closeWAL(t, createWAL(t, fsys, path))
	f, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err == nil {
		_ = f.Close() // the missing error is the failure reported
	}
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("OpenFile(existing, O_CREATE|O_EXCL): error %v, want fs.ErrExist", err)
	}
}

func walOpenMissing(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	for _, flag := range []int{os.O_RDONLY, os.O_RDWR} {
		f, err := fsys.OpenFile(filepath.Join(root, "missing"), flag)
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("OpenFile(missing, %#x): error %v, want fs.ErrNotExist", flag, err)
		}
	}
}

func walSymlink(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	target := filepath.Join(root, "target")
	closeWAL(t, createWAL(t, fsys, target))
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}
	f, err := fsys.OpenFile(link, os.O_RDWR)
	if err == nil {
		_ = f.Close() // the missing error is the failure reported
		t.Fatal("OpenFile(symlink) succeeded, want a refusal of the symlinked final component")
	}
}

func walPermissions(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	path := filepath.Join(root, "file")
	closeWAL(t, createWAL(t, fsys, path))
	checkMode(t, path, 0o600)
	dir := filepath.Join(root, "a", "b")
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	checkMode(t, filepath.Join(root, "a"), 0o700)
	checkMode(t, dir, 0o700)
}

func walRoundTrip(t *testing.T, env *testfw.Env, fsys faultfs.WALBackend, root string) {
	r := env.Rand()
	f := createWAL(t, fsys, filepath.Join(root, "log"))
	defer closeWAL(t, f)
	var model []byte
	for range testfw.AtLeast(r, 4) {
		p := randBytes(r, length(r))
		writeWAL(t, f, p)
		model = append(model, p...)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if end, err := f.Seek(0, io.SeekEnd); err != nil || end != int64(len(model)) {
		t.Fatalf("Seek(0, SeekEnd) = %d, %v; want %d", end, err, len(model))
	}
	off := r.Int64N(int64(len(model)))
	if pos, err := f.Seek(off, io.SeekStart); err != nil || pos != off {
		t.Fatalf("Seek(%d, SeekStart) = %d, %v", off, pos, err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read from %d: %v", off, err)
	}
	if !bytes.Equal(got, model[off:]) {
		t.Fatalf("read from %d returned %d bytes that differ from the %d written", off, len(got), len(model)-int(off))
	}
	// An overwrite in the middle through Seek + Write.
	p := randBytes(r, 1+r.IntN(len(model)-int(off)))
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		t.Fatalf("Seek(%d, SeekStart): %v", off, err)
	}
	writeWAL(t, f, p)
	copy(model[off:], p)
	shrink := r.Int64N(int64(len(model)) + 1)
	if err := f.Truncate(shrink); err != nil {
		t.Fatalf("Truncate(%d): %v", shrink, err)
	}
	model = model[:shrink]
	if end, err := f.Seek(0, io.SeekEnd); err != nil || end != shrink {
		t.Fatalf("Seek(0, SeekEnd) after Truncate(%d) = %d, %v", shrink, end, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync after Truncate: %v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek(0, SeekStart): %v", err)
	}
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, model) {
		t.Fatalf("read after overwrite and Truncate: %d bytes, %v; want the %d-byte model", len(got), err, len(model))
	}
}

func walRenameReplaces(t *testing.T, env *testfw.Env, fsys faultfs.WALBackend, root string) {
	r := env.Rand()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	a, b := randBytes(r, length(r)), randBytes(r, length(r))
	for _, w := range []struct {
		path string
		data []byte
	}{{src, a}, {dst, b}} {
		f := createWAL(t, fsys, w.path)
		writeWAL(t, f, w.data)
		closeWAL(t, f)
	}
	if err := fsys.Rename(src, dst); err != nil {
		t.Fatalf("Rename onto an existing file: %v", err)
	}
	if got := readWAL(t, fsys, dst); !bytes.Equal(got, a) {
		t.Fatalf("after Rename the target holds %d bytes that are not the source's %d", len(got), len(a))
	}
	f, err := fsys.OpenFile(src, os.O_RDONLY)
	if err == nil {
		_ = f.Close() // the missing error is the failure reported
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenFile of the renamed source: error %v, want fs.ErrNotExist", err)
	}
}

func walRemove(t *testing.T, fsys faultfs.WALBackend, root string, caps Caps) {
	path := filepath.Join(root, "file")
	closeWAL(t, createWAL(t, fsys, path))
	if err := fsys.Remove(path); err != nil {
		t.Fatalf("Remove of a file: %v", err)
	}
	if f, err := fsys.OpenFile(path, os.O_RDONLY); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			_ = f.Close() // the missing error is the failure reported
		}
		t.Fatalf("OpenFile after Remove: error %v, want fs.ErrNotExist", err)
	}
	dir := filepath.Join(root, "empty")
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := fsys.Remove(dir); err != nil {
		t.Fatalf("Remove of an empty directory: %v", err)
	}
	checkAbsentRemove(t, fsys.Remove(filepath.Join(root, "missing")), caps)
}

func walParentDirSync(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	sub := filepath.Join(root, "sub")
	if err := fsys.MkdirAll(sub); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	child := filepath.Join(sub, "file")
	closeWAL(t, createWAL(t, fsys, child))
	if err := fsys.ParentDirSync(child); err != nil {
		t.Fatalf("ParentDirSync(%s): %v", child, err)
	}
	if err := fsys.ParentDirSync(sub); err != nil {
		t.Fatalf("ParentDirSync(%s): %v", sub, err)
	}
}

func walReadDir(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	dir := filepath.Join(root, "d")
	if err := fsys.MkdirAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, name := range []string{"c", "a", "b"} {
		closeWAL(t, createWAL(t, fsys, filepath.Join(dir, name)))
	}
	names, err := fsys.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	slices.Sort(names) // the WAL seam promises names, not an order
	if want := []string{"a", "b", "c", "sub"}; !slices.Equal(names, want) {
		t.Fatalf("ReadDir = %v, want the names %v", names, want)
	}
	if _, err := fsys.ReadDir(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir of a missing directory: error %v, want fs.ErrNotExist", err)
	}
}

func walMkdirAll(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	dir := filepath.Join(root, "x", "y", "z")
	for i := range 2 {
		if err := fsys.MkdirAll(dir); err != nil {
			t.Fatalf("MkdirAll call %d: %v", i+1, err)
		}
	}
	closeWAL(t, createWAL(t, fsys, filepath.Join(dir, "file")))
	if err := fsys.MkdirAll(dir); err != nil {
		t.Fatalf("MkdirAll of a populated directory: %v", err)
	}
}

func walConcurrent(t *testing.T, env *testfw.Env, fsys faultfs.WALBackend, root string) {
	rngs := make([]*rand.Rand, workers)
	for i := range rngs {
		rngs[i] = env.Fork()
	}
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			errs[w] = walWorker(fsys, filepath.Join(root, fmt.Sprintf("w%d", w)), rngs[w])
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// walWorker creates path, writes random bytes, syncs, renames, reads them
// back and removes the file: one goroutine's share of walConcurrent.
func walWorker(fsys faultfs.WALBackend, path string, r *rand.Rand) (err error) {
	f, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		return fmt.Errorf("%s: OpenFile: %w", path, err)
	}
	var model []byte
	for range 4 {
		p := randBytes(r, length(r))
		if n, err := f.Write(p); n != len(p) || err != nil {
			return errors.Join(fmt.Errorf("%s: Write(%d) = %d, %w", path, len(p), n, err), f.Close())
		}
		model = append(model, p...)
	}
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("%s: Sync: %w", path, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%s: Close: %w", path, err)
	}
	moved := path + ".moved"
	if err := fsys.Rename(path, moved); err != nil {
		return fmt.Errorf("%s: Rename: %w", path, err)
	}
	if err := fsys.ParentDirSync(moved); err != nil {
		return fmt.Errorf("%s: ParentDirSync: %w", moved, err)
	}
	g, err := fsys.OpenFile(moved, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("%s: OpenFile: %w", moved, err)
	}
	got, err := io.ReadAll(g)
	if cerr := g.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return fmt.Errorf("%s: read: %w", moved, err)
	case !bytes.Equal(got, model):
		return fmt.Errorf("%s: read back %d bytes that differ from the %d written", moved, len(got), len(model))
	}
	if err := fsys.Remove(moved); err != nil {
		return fmt.Errorf("%s: Remove: %w", moved, err)
	}
	return nil
}

func walClosed(t *testing.T, _ *testfw.Env, fsys faultfs.WALBackend, root string) {
	f := createWAL(t, fsys, filepath.Join(root, "closed"))
	writeWAL(t, f, []byte("data"))
	closeWAL(t, f)
	if _, err := f.Write([]byte("x")); err == nil {
		t.Fatal("Write after Close succeeded")
	}
	if _, err := f.Seek(0, io.SeekStart); err == nil {
		t.Fatal("Seek after Close succeeded")
	}
	if _, err := f.Read(make([]byte, 4)); err == nil {
		t.Fatal("Read after Close succeeded")
	}
	if err := f.Truncate(0); err == nil {
		t.Fatal("Truncate after Close succeeded")
	}
}
