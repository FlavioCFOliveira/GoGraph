package faultfs_test

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// backend is one filesystem the wrappers are tested over: simdisk or the
// operating system (the RAM drive when TMPDIR points there).
type backend struct {
	name string
	dir  string // an existing directory for the test's files
	page pagefile.FS
	wal  faultfs.WALBackend
	disk *simdisk.Disk // nil on the OS backend
}

var backendNames = []string{"simdisk", "os"}

func newBackend(t *testing.T, env *testfw.Env, name string) backend {
	t.Helper()
	if name == "os" {
		return backend{name: name, dir: env.TempDir(), page: pagefile.NewOSFS(nil), wal: faultfs.OSWALFS{}}
	}
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	const dir = "t"
	if err := d.MkdirAll(dir, 0); err != nil {
		t.Fatalf("simdisk MkdirAll: %v", err)
	}
	return backend{name: name, dir: dir, page: d.PageFS(), wal: d.WALFS(), disk: d}
}

// eachBackend runs fn in one subtest per backend.
func eachBackend(t *testing.T, fn func(t *testing.T, env *testfw.Env, b backend)) {
	t.Helper()
	for _, name := range backendNames {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			fn(t, env, newBackend(t, env, name))
		})
	}
}

func (b backend) path(name string) string { return filepath.Join(b.dir, name) }

// names lists dir on the backend, bypassing every wrapper.
func (b backend) names(t *testing.T, dir string) []string {
	t.Helper()
	names, err := b.wal.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	return names
}

// readAll returns the content of path on the backend, bypassing every wrapper.
func (b backend) readAll(t *testing.T, path string) []byte {
	t.Helper()
	f, err := b.wal.OpenFile(path, os.O_RDONLY)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// writeFile writes data to a new file at path on the backend and syncs it,
// bypassing every wrapper.
func (b backend) writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := b.wal.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func cfg(env *testfw.Env) faultfs.Config { return faultfs.Config{Rand: env.Fork()} }

func openData(t *testing.T, p *faultfs.PageFS, path string) pagefile.File {
	t.Helper()
	f, err := p.OpenFile(path, os.O_CREATE|os.O_RDWR, pagefile.Buffered)
	if err != nil {
		t.Fatalf("PageFS.OpenFile %s: %v", path, err)
	}
	return f
}

func openWALFile(t *testing.T, w *faultfs.WALFS, path string) wal.WALFile {
	t.Helper()
	f, err := w.OpenFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("WALFS.OpenFile %s: %v", path, err)
	}
	return f
}

func mustClose(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func randBytes(env *testfw.Env, n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(env.Rand().Uint32())
	}
	return p
}

// bitDiff returns the number of differing bits of two equal-length slices.
func bitDiff(a, b []byte) int {
	n := 0
	for i := range a {
		n += bits.OnesCount8(a[i] ^ b[i])
	}
	return n
}

// requireInjected fails t unless err is an injected fault wrapping want.
func requireInjected(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, faultfs.ErrInjected) || !errors.Is(err, want) {
		t.Fatalf("%s: error %v, want an injected fault wrapping %v", what, err, want)
	}
	var fe *faultfs.FaultError
	if !errors.As(err, &fe) {
		t.Fatalf("%s: error %v is not a *faultfs.FaultError", what, err)
	}
}

// recTB records the failures reported to it instead of failing the test.
type recTB struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
}

func (r *recTB) Helper() {}

func (r *recTB) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

func (r *recTB) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

// countingPageFS counts the Sync, SyncDir and Close calls that reach the
// wrapped data-file filesystem.
type countingPageFS struct {
	pagefile.FS
	syncs, dirSyncs, closes atomic.Int64
}

func (c *countingPageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f, err := c.FS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &countingFile{File: f, fs: c}, nil
}

func (c *countingPageFS) SyncDir(dir string) error {
	c.dirSyncs.Add(1)
	return c.FS.SyncDir(dir)
}

type countingFile struct {
	pagefile.File
	fs *countingPageFS
}

func (f *countingFile) Sync() error {
	f.fs.syncs.Add(1)
	return f.File.Sync()
}

func (f *countingFile) Close() error {
	f.fs.closes.Add(1)
	return f.File.Close()
}

// countingWALFS counts the Sync, ParentDirSync and Close calls that reach the
// wrapped WAL filesystem.
type countingWALFS struct {
	faultfs.WALBackend
	syncs, dirSyncs, closes atomic.Int64
}

func (c *countingWALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	f, err := c.WALBackend.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return &countingWALFile{WALFile: f, fs: c}, nil
}

func (c *countingWALFS) ParentDirSync(child string) error {
	c.dirSyncs.Add(1)
	return c.WALBackend.ParentDirSync(child)
}

type countingWALFile struct {
	wal.WALFile
	fs *countingWALFS
}

func (f *countingWALFile) Sync() error {
	f.fs.syncs.Add(1)
	return f.WALFile.Sync()
}

func (f *countingWALFile) Close() error {
	f.fs.closes.Add(1)
	return f.WALFile.Close()
}

// containsAll reports whether s contains every one of subs.
func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }
